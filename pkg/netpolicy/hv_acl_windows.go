//go:build windows

package netpolicy

import (
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-ole/go-ole"
	"github.com/go-ole/go-ole/oleutil"

	"github.com/coldthunder11/lockaway/pkg/types"
)

// hvExtACLRule represents a single Hyper-V Msvm_EthernetSwitchPortExtendedAclSettingData rule.
// Action: 1 = Allow, 2 = Deny
// Direction: 1 = Inbound, 2 = Outbound
// Weight: 1..65500 (higher weight = higher priority; each rule on a port must use a distinct Weight).
type hvExtACLRule struct {
	Action          int
	Direction       int
	Protocol        string
	LocalPort       string
	RemoteIPAddress string
	RemotePort      string
	Weight          int
	Stateful        bool
}

const (
	hvActionAllow = 1
	hvActionDeny  = 2

	hvDirInbound  = 1
	hvDirOutbound = 2

	// Weight bands for Hyper-V Extended Port ACLs (higher = higher priority).
	hvWeightInboundStart  = 60000
	hvWeightDNSAllowStart = 60000
	hvWeightDNSBlockStart = 55000
	hvWeightDenyStart     = 50000
	hvWeightAllowStart    = 40000
	hvWeightDefault       = 100
)

func hvOutRule(action int, proto, remoteIP, remotePort string, weight int, stateful bool) hvExtACLRule {
	return hvExtACLRule{
		Action:          action,
		Direction:       hvDirOutbound,
		Protocol:        proto,
		RemoteIPAddress: remoteIP,
		RemotePort:      remotePort,
		Weight:          weight,
		Stateful:        stateful,
	}
}

// buildInitialHyperVPortACLs translates a NetworkPolicy into Hyper-V vSwitch Stateful Extended Port ACLs.
// Returns the initial rules and the next available Weight in the Allow band for dynamic DNS-resolved IPs.
func buildInitialHyperVPortACLs(p *types.NetworkPolicy, gwIP string, useDNS bool) ([]hvExtACLRule, int) {
	var rules []hvExtACLRule

	// 1. Weight 60000..55000: Lock DNS to LockAway's built-in interceptor on gwIP:53 and block external DNS/DoT.
	if useDNS && gwIP != "" {
		gwCIDR := gwIP + "/32"
		rules = append(rules,
			hvOutRule(hvActionAllow, "UDP", gwCIDR, "53", hvWeightDNSAllowStart, true),
			hvOutRule(hvActionAllow, "TCP", gwCIDR, "53", hvWeightDNSAllowStart-1, true),
			hvOutRule(hvActionDeny, "UDP", "ANY", "53", hvWeightDNSBlockStart, false),
			hvOutRule(hvActionDeny, "TCP", "ANY", "53", hvWeightDNSBlockStart-1, false),
			hvOutRule(hvActionDeny, "TCP", "ANY", "853", hvWeightDNSBlockStart-2, false),
		)
	}

	// 2. Weight 50000 down: Explicit Deny rules (DenyCIDRs, BlockPrivateNet, DenyPorts).
	wDeny := hvWeightDenyStart
	var denyCIDRs []string
	denyCIDRs = append(denyCIDRs, p.DenyCIDRs...)
	if p.BlockPrivateNet {
		denyCIDRs = append(denyCIDRs, PrivateCIDRs...)
	}
	for _, cidr := range denyCIDRs {
		rules = append(rules, hvOutRule(hvActionDeny, "ANY", cidr, "ANY", wDeny, false))
		wDeny--
	}
	for _, port := range p.DenyPorts {
		if port == 0 {
			continue
		}
		ps := strconv.Itoa(int(port))
		rules = append(rules,
			hvOutRule(hvActionDeny, "TCP", "ANY", ps, wDeny, false),
			hvOutRule(hvActionDeny, "UDP", "ANY", ps, wDeny-1, false),
		)
		wDeny -= 2
	}

	// 3. Weight 40000 down: Explicit Allow rules (AllowCIDRs; in allowlist mode, dynamic DNS-resolved IPs
	// continue decrementing from the returned nextAllowWeight).
	wAllow := hvWeightAllowStart
	if len(p.AllowCIDRs) > 0 {
		for _, cidr := range p.AllowCIDRs {
			rules = appendHyperVPortAllowRules(rules, cidr, p.AllowPorts, &wAllow)
		}
	} else if p.Mode != types.NetworkModeAllowlist && len(p.AllowPorts) > 0 {
		rules = appendHyperVPortAllowRules(rules, "ANY", p.AllowPorts, &wAllow)
	}

	// 4. Weight 100: Default catch-all outbound rule.
	if p.Mode == types.NetworkModeAllowlist || (p.Mode != types.NetworkModeAllowlist && len(p.AllowPorts) > 0) {
		rules = append(rules, hvOutRule(hvActionDeny, "ANY", "ANY", "ANY", hvWeightDefault, false))
	} else if len(rules) > 0 {
		// In denylist / allow_all+block_private_net mode, explicitly allow remaining TCP/UDP statefully
		// and fallback ANY statelessly at lower weights so normal traffic works seamlessly.
		rules = append(rules,
			hvOutRule(hvActionAllow, "TCP", "ANY", "ANY", hvWeightDefault+2, true),
			hvOutRule(hvActionAllow, "UDP", "ANY", "ANY", hvWeightDefault+1, true),
			hvOutRule(hvActionAllow, "ANY", "ANY", "ANY", hvWeightDefault, false),
		)
	}

	return rules, wAllow
}

// --- Native in-process COM/WMI worker (zero powershell.exe spawn) ---

type hvWMIApplyReq struct {
	endpointID string
	rules      []hvExtACLRule
	replace    bool
	resp       chan error
}

type hvWMIJobError struct {
	msg string
}

func (e *hvWMIJobError) Error() string { return e.msg }

type hvWMIPortNotFoundError struct {
	endpointID string
}

func (e *hvWMIPortNotFoundError) Error() string {
	return fmt.Sprintf("Hyper-V vSwitch port not found for endpoint %s", e.endpointID)
}

type hvWMIWorker struct {
	applyCh      chan hvWMIApplyReq
	invalidateCh chan string

	wbemSvcVar             *ole.VARIANT
	switchMgmtSvcVar       *ole.VARIANT
	defaultACLVar          *ole.VARIANT
	addFeatureInTmplVar    *ole.VARIANT
	removeFeatureInTmplVar *ole.VARIANT
	portPaths              map[string]string
}

var (
	hvWorkerOnce    sync.Once
	hvWorkerStarted atomic.Bool
	hvWorkerInst    *hvWMIWorker
)

func getHyperVWMIWorker() *hvWMIWorker {
	hvWorkerOnce.Do(func() {
		w := &hvWMIWorker{
			applyCh:      make(chan hvWMIApplyReq, 32),
			invalidateCh: make(chan string, 64),
			portPaths:    make(map[string]string),
		}
		hvWorkerInst = w
		hvWorkerStarted.Store(true)
		go w.run()
	})
	return hvWorkerInst
}

// applyHyperVExtendedPortACLs attaches one or more Msvm_EthernetSwitchPortExtendedAclSettingData rules
// to the Hyper-V vSwitch port whose ElementName matches endpointID via direct in-process COM/WMI.
func applyHyperVExtendedPortACLs(endpointID string, rules []hvExtACLRule) error {
	if len(rules) == 0 {
		return nil
	}
	w := getHyperVWMIWorker()
	resp := make(chan error, 1)
	w.applyCh <- hvWMIApplyReq{
		endpointID: strings.TrimSpace(endpointID),
		rules:      rules,
		resp:       resp,
	}
	return <-resp
}

// replaceHyperVExtendedPortACLs removes all existing Msvm_EthernetSwitchPortExtendedAclSettingData
// rules on the Hyper-V vSwitch port for endpointID and atomically applies rules in their place.
func replaceHyperVExtendedPortACLs(endpointID string, rules []hvExtACLRule) error {
	w := getHyperVWMIWorker()
	resp := make(chan error, 1)
	w.applyCh <- hvWMIApplyReq{
		endpointID: strings.TrimSpace(endpointID),
		rules:      rules,
		replace:    true,
		resp:       resp,
	}
	return <-resp
}

// invalidateHyperVPortCache removes a released endpoint's cached WMI port path from the COM/WMI worker.
func invalidateHyperVPortCache(endpointID string) {
	if !hvWorkerStarted.Load() || hvWorkerInst == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(endpointID))
	if key == "" {
		return
	}
	select {
	case hvWorkerInst.invalidateCh <- key:
	default:
	}
}

func (w *hvWMIWorker) run() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	// Initialize COM on this dedicated OS thread (ignore S_FALSE / RPC_E_CHANGED_MODE).
	_ = ole.CoInitializeEx(0, ole.COINIT_MULTITHREADED)
	defer ole.CoUninitialize()

	for {
		// Drain pending invalidations before processing apply requests.
		select {
		case key := <-w.invalidateCh:
			delete(w.portPaths, key)
			continue
		default:
		}

		select {
		case key := <-w.invalidateCh:
			delete(w.portPaths, key)
		case req := <-w.applyCh:
			req.resp <- w.handleApply(req.endpointID, req.rules, req.replace)
		}
	}
}

func clearWMIVar(vp **ole.VARIANT) {
	if *vp != nil {
		_ = (*vp).Clear()
		*vp = nil
	}
}

func (w *hvWMIWorker) resetSession() {
	clearWMIVar(&w.removeFeatureInTmplVar)
	clearWMIVar(&w.addFeatureInTmplVar)
	clearWMIVar(&w.defaultACLVar)
	clearWMIVar(&w.switchMgmtSvcVar)
	clearWMIVar(&w.wbemSvcVar)
	w.portPaths = make(map[string]string)
}

func (w *hvWMIWorker) ensureConnected() error {
	if w.wbemSvcVar != nil && w.switchMgmtSvcVar != nil && w.defaultACLVar != nil && w.addFeatureInTmplVar != nil && w.removeFeatureInTmplVar != nil {
		return nil
	}
	w.resetSession()

	unknown, err := oleutil.CreateObject("WbemScripting.SWbemLocator")
	if err != nil {
		return fmt.Errorf("create WbemScripting.SWbemLocator: %w", err)
	}
	defer unknown.Release()

	locator, err := unknown.QueryInterface(ole.IID_IDispatch)
	if err != nil {
		return fmt.Errorf("query IDispatch on SWbemLocator: %w", err)
	}
	defer locator.Release()

	wbemSvcVar, err := oleutil.CallMethod(locator, "ConnectServer", ".", `root\virtualization\v2`)
	if err != nil {
		return fmt.Errorf(`WMI ConnectServer root\virtualization\v2: %w`, err)
	}
	w.wbemSvcVar = wbemSvcVar
	wbemSvc := wbemSvcVar.ToIDispatch()

	switchMgmtSvcVar, err := queryFirstWMIObject(wbemSvc, "SELECT * FROM Msvm_VirtualEthernetSwitchManagementService")
	if err != nil {
		w.resetSession()
		return fmt.Errorf("query Msvm_VirtualEthernetSwitchManagementService: %w", err)
	}
	if switchMgmtSvcVar == nil {
		w.resetSession()
		return fmt.Errorf("Msvm_VirtualEthernetSwitchManagementService not found")
	}
	w.switchMgmtSvcVar = switchMgmtSvcVar

	defaultACLVar, err := queryFirstWMIObject(wbemSvc, "SELECT * FROM Msvm_EthernetSwitchPortExtendedAclSettingData WHERE InstanceID LIKE '%Default%'")
	if err != nil {
		w.resetSession()
		return fmt.Errorf("query default Msvm_EthernetSwitchPortExtendedAclSettingData: %w", err)
	}
	if defaultACLVar == nil {
		w.resetSession()
		return fmt.Errorf("default Msvm_EthernetSwitchPortExtendedAclSettingData template not found")
	}
	w.defaultACLVar = defaultACLVar

	methodsVar, err := oleutil.GetProperty(switchMgmtSvcVar.ToIDispatch(), "Methods_")
	if err != nil {
		w.resetSession()
		return fmt.Errorf("get Methods_ on switch management service: %w", err)
	}
	defer methodsVar.Clear()

	methodVar, err := oleutil.CallMethod(methodsVar.ToIDispatch(), "Item", "AddFeatureSettings")
	if err != nil {
		w.resetSession()
		return fmt.Errorf("get AddFeatureSettings method descriptor: %w", err)
	}
	defer methodVar.Clear()

	inTmplVar, err := oleutil.GetProperty(methodVar.ToIDispatch(), "InParameters")
	if err != nil {
		w.resetSession()
		return fmt.Errorf("get AddFeatureSettings InParameters: %w", err)
	}
	w.addFeatureInTmplVar = inTmplVar

	rmMethodVar, err := oleutil.CallMethod(methodsVar.ToIDispatch(), "Item", "RemoveFeatureSettings")
	if err != nil {
		w.resetSession()
		return fmt.Errorf("get RemoveFeatureSettings method descriptor: %w", err)
	}
	defer rmMethodVar.Clear()

	rmInTmplVar, err := oleutil.GetProperty(rmMethodVar.ToIDispatch(), "InParameters")
	if err != nil {
		w.resetSession()
		return fmt.Errorf("get RemoveFeatureSettings InParameters: %w", err)
	}
	w.removeFeatureInTmplVar = rmInTmplVar
	return nil
}

func (w *hvWMIWorker) handleApply(endpointID string, rules []hvExtACLRule, replace bool) error {
	err := w.applyOnce(endpointID, rules, replace)
	if err == nil {
		return nil
	}
	// Do not mask deterministic WMI validation/job errors or missing-port errors with a blind reconnect.
	var jobErr *hvWMIJobError
	var notFoundErr *hvWMIPortNotFoundError
	if errors.As(err, &jobErr) || errors.As(err, &notFoundErr) {
		return fmt.Errorf("apply Hyper-V Extended Port ACLs (%d rules): %w", len(rules), err)
	}

	// Transient COM/WMI disconnect or stale cached object: reset session and retry once.
	w.resetSession()
	if retryErr := w.applyOnce(endpointID, rules, replace); retryErr != nil {
		return fmt.Errorf("apply Hyper-V Extended Port ACLs (%d rules): %w", len(rules), retryErr)
	}
	return nil
}

func (w *hvWMIWorker) applyOnce(endpointID string, rules []hvExtACLRule, replace bool) error {
	if err := w.ensureConnected(); err != nil {
		return err
	}

	portPath, err := w.resolvePortPath(endpointID)
	if err != nil {
		return err
	}

	if replace {
		existingPaths, err := w.queryPortACLPaths(portPath)
		if err != nil {
			return fmt.Errorf("query existing Hyper-V port ACLs: %w", err)
		}
		if len(existingPaths) > 0 {
			if err := w.execRemoveFeatureSettings(existingPaths); err != nil {
				return err
			}
		}
	}

	if len(rules) == 0 {
		return nil
	}

	mofList := make([]string, 0, len(rules))
	for _, r := range rules {
		text, err := w.buildACLText(r)
		if err != nil {
			return err
		}
		mofList = append(mofList, text)
	}

	return w.execAddFeatureSettings(portPath, mofList)
}

func (w *hvWMIWorker) resolvePortPath(endpointID string) (string, error) {
	key := strings.ToLower(endpointID)
	if p, ok := w.portPaths[key]; ok && p != "" {
		return p, nil
	}

	wbemSvc := w.wbemSvcVar.ToIDispatch()
	escaped := strings.ReplaceAll(strings.ReplaceAll(endpointID, `\`, `\\`), `'`, `\'`)
	query := fmt.Sprintf("SELECT * FROM Msvm_EthernetPortAllocationSettingData WHERE ElementName = '%s'", escaped)

	for attempt := 0; attempt < 15; attempt++ {
		portVar, err := queryFirstWMIObject(wbemSvc, query)
		if err != nil {
			return "", fmt.Errorf("query Hyper-V vSwitch port %s: %w", endpointID, err)
		}
		if portVar != nil {
			pathStr, err := getWMIObjectPath(portVar.ToIDispatch())
			_ = portVar.Clear()
			if err != nil {
				return "", fmt.Errorf("read __PATH for Hyper-V vSwitch port %s: %w", endpointID, err)
			}
			w.portPaths[key] = pathStr
			return pathStr, nil
		}
		if attempt < 14 {
			time.Sleep(100 * time.Millisecond)
		}
	}
	return "", &hvWMIPortNotFoundError{endpointID: endpointID}
}

func (w *hvWMIWorker) buildACLText(r hvExtACLRule) (string, error) {
	clonedVar, err := oleutil.CallMethod(w.defaultACLVar.ToIDispatch(), "Clone_")
	if err != nil {
		return "", fmt.Errorf("clone default ExtendedAclSettingData: %w", err)
	}
	defer clonedVar.Clear()

	a := clonedVar.ToIDispatch()
	localPort := r.LocalPort
	if localPort == "" {
		localPort = "ANY"
	}

	props := []struct {
		name string
		val  interface{}
	}{
		{"Action", r.Action},
		{"Direction", r.Direction},
		{"Protocol", r.Protocol},
		{"LocalIPAddress", "ANY"},
		{"LocalPort", localPort},
		{"RemoteIPAddress", r.RemoteIPAddress},
		{"RemotePort", r.RemotePort},
		{"Weight", r.Weight},
		{"Stateful", r.Stateful},
	}
	if !r.Stateful {
		// Hyper-V WMI rejects Stateful=false unless IdleSessionTimeout is explicitly 0 (ErrorCode 32773).
		props = append(props, struct {
			name string
			val  interface{}
		}{"IdleSessionTimeout", 0})
	}
	for _, prop := range props {
		if err := putWMIProperty(a, prop.name, prop.val); err != nil {
			return "", fmt.Errorf("set ACL property %s=%v: %w", prop.name, prop.val, err)
		}
	}

	// wbemObjectTextFormatCimDtd20 = 1 (matches .NET ManagementBaseObject.GetText(1)).
	textVar, err := oleutil.CallMethod(a, "GetText_", 1)
	if err != nil {
		// Fallback to MOF text if GetText_ is unavailable.
		textVar, err = oleutil.CallMethod(a, "GetObjectText_", 0)
		if err != nil {
			return "", fmt.Errorf("serialize ACL setting data: %w", err)
		}
	}
	defer textVar.Clear()
	return textVar.ToString(), nil
}

func appendHyperVPortAllowRules(rules []hvExtACLRule, cidr string, ports []uint16, weight *int) []hvExtACLRule {
	if len(ports) > 0 {
		for _, port := range ports {
			if port == 0 {
				continue
			}
			ps := strconv.Itoa(int(port))
			rules = append(rules,
				hvExtACLRule{Action: hvActionAllow, Direction: hvDirOutbound, Protocol: "TCP", RemoteIPAddress: cidr, RemotePort: ps, Weight: *weight, Stateful: true},
				hvExtACLRule{Action: hvActionAllow, Direction: hvDirOutbound, Protocol: "UDP", RemoteIPAddress: cidr, RemotePort: ps, Weight: *weight - 1, Stateful: true},
			)
			*weight -= 2
		}
		return rules
	}
	rules = append(rules,
		hvExtACLRule{Action: hvActionAllow, Direction: hvDirOutbound, Protocol: "TCP", RemoteIPAddress: cidr, RemotePort: "ANY", Weight: *weight, Stateful: true},
		hvExtACLRule{Action: hvActionAllow, Direction: hvDirOutbound, Protocol: "UDP", RemoteIPAddress: cidr, RemotePort: "ANY", Weight: *weight - 1, Stateful: true},
	)
	*weight -= 2
	return rules
}

func (w *hvWMIWorker) execAddFeatureSettings(portPath string, mofList []string) error {
	return w.execFeatureSettingsMethod("AddFeatureSettings", w.addFeatureInTmplVar, portPath, mofList)
}

func (w *hvWMIWorker) execRemoveFeatureSettings(featurePaths []string) error {
	return w.execFeatureSettingsMethod("RemoveFeatureSettings", w.removeFeatureInTmplVar, "", featurePaths)
}

func (w *hvWMIWorker) execFeatureSettingsMethod(methodName string, tmplVar *ole.VARIANT, portPath string, featureSettings []string) error {
	inParamsVar, err := oleutil.CallMethod(tmplVar.ToIDispatch(), "SpawnInstance_")
	if err != nil {
		return fmt.Errorf("spawn %s InParameters: %w", methodName, err)
	}
	defer inParamsVar.Clear()

	inParams := inParamsVar.ToIDispatch()
	if portPath != "" {
		if err := putWMIProperty(inParams, "AffectedConfiguration", portPath); err != nil {
			return fmt.Errorf("set AffectedConfiguration: %w", err)
		}
	}
	if err := putWMIProperty(inParams, "FeatureSettings", featureSettings); err != nil {
		return fmt.Errorf("set %s FeatureSettings: %w", methodName, err)
	}

	outParamsVar, err := oleutil.CallMethod(w.switchMgmtSvcVar.ToIDispatch(), "ExecMethod_", methodName, inParams)
	if err != nil {
		return fmt.Errorf("ExecMethod_ %s: %w", methodName, err)
	}
	defer outParamsVar.Clear()

	outParams := outParamsVar.ToIDispatch()
	rv, err := getWMIIntProperty(outParams, "ReturnValue")
	if err != nil {
		return fmt.Errorf("read %s ReturnValue: %w", methodName, err)
	}
	if rv == 0 {
		return nil
	}
	if rv == 4096 {
		jobPath, err := getWMIStringProperty(outParams, "Job")
		if err != nil || jobPath == "" {
			return &hvWMIJobError{msg: fmt.Sprintf("%s returned 4096 without valid Job path (err=%v)", methodName, err)}
		}
		return w.waitForJob(methodName, jobPath)
	}
	return &hvWMIJobError{msg: fmt.Sprintf("%s failed: ReturnValue=%d", methodName, rv)}
}

func (w *hvWMIWorker) waitForJob(methodName, jobPath string) error {
	wbemSvc := w.wbemSvcVar.ToIDispatch()
	deadline := time.Now().Add(30 * time.Second)

	for {
		jobVar, err := oleutil.CallMethod(wbemSvc, "Get", jobPath)
		if err != nil {
			return fmt.Errorf("get WMI job %s: %w", jobPath, err)
		}
		job := jobVar.ToIDispatch()
		jobState, err := getWMIIntProperty(job, "JobState")
		if err != nil {
			_ = jobVar.Clear()
			return fmt.Errorf("read WMI job JobState: %w", err)
		}
		if jobState == 3 || jobState == 4 {
			_ = jobVar.Clear()
			if time.Now().After(deadline) {
				return &hvWMIJobError{msg: fmt.Sprintf("%s job timed out in state %d", methodName, jobState)}
			}
			time.Sleep(15 * time.Millisecond)
			continue
		}

		errCode, _ := getWMIIntProperty(job, "ErrorCode")
		errDesc, _ := getWMIStringProperty(job, "ErrorDescription")
		_ = jobVar.Clear()

		if jobState == 7 && errCode == 0 {
			return nil
		}
		return &hvWMIJobError{
			msg: fmt.Sprintf("%s job failed: JobState=%d ErrorCode=%d Desc=%s", methodName, jobState, errCode, errDesc),
		}
	}
}

// queryFirstWMIObject executes a WQL query and returns the first matching SWbemObject VARIANT
// (caller owns and must Clear it), or (nil, nil) if the result set is empty.
func queryFirstWMIObject(wbemSvc *ole.IDispatch, wql string) (*ole.VARIANT, error) {
	// wbemFlagForwardOnly (0x20) | wbemFlagReturnImmediately (0x10) = 48 for fastest enumeration.
	resVar, err := oleutil.CallMethod(wbemSvc, "ExecQuery", wql, "WQL", 48)
	if err != nil {
		return nil, err
	}
	defer resVar.Clear()

	newEnumVar, err := resVar.ToIDispatch().GetProperty("_NewEnum")
	if err != nil {
		return nil, err
	}
	defer newEnumVar.Clear()

	enum, err := newEnumVar.ToIUnknown().IEnumVARIANT(ole.IID_IEnumVariant)
	if err != nil {
		return nil, err
	}
	defer enum.Release()

	item, length, err := enum.Next(1)
	if length == 0 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := item
	return &out, nil
}

// queryPortACLPaths returns the WMI __PATH of every Msvm_EthernetSwitchPortExtendedAclSettingData
// currently associated with the given Hyper-V vSwitch port __PATH.
func (w *hvWMIWorker) queryPortACLPaths(portPath string) ([]string, error) {
	portVar, err := oleutil.CallMethod(w.wbemSvcVar.ToIDispatch(), "Get", portPath)
	if err != nil {
		return nil, fmt.Errorf("get port object %s: %w", portPath, err)
	}
	defer portVar.Clear()

	assocVar, err := oleutil.CallMethod(portVar.ToIDispatch(), "Associators_", "", "Msvm_EthernetSwitchPortExtendedAclSettingData")
	if err != nil {
		return nil, fmt.Errorf("Associators_ ExtendedAclSettingData: %w", err)
	}
	defer assocVar.Clear()

	newEnumVar, err := assocVar.ToIDispatch().GetProperty("_NewEnum")
	if err != nil {
		return nil, err
	}
	defer newEnumVar.Clear()

	enum, err := newEnumVar.ToIUnknown().IEnumVARIANT(ole.IID_IEnumVariant)
	if err != nil {
		return nil, err
	}
	defer enum.Release()

	var paths []string
	for {
		item, length, err := enum.Next(1)
		if length == 0 {
			break
		}
		if err != nil {
			return nil, err
		}
		p, pErr := getWMIObjectPath(item.ToIDispatch())
		_ = item.Clear()
		if pErr != nil {
			return nil, pErr
		}
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

func getWMIObjectPath(obj *ole.IDispatch) (string, error) {
	pathObjVar, err := oleutil.GetProperty(obj, "Path_")
	if err != nil {
		return "", err
	}
	defer pathObjVar.Clear()

	pathStrVar, err := oleutil.GetProperty(pathObjVar.ToIDispatch(), "Path")
	if err != nil {
		return "", err
	}
	defer pathStrVar.Clear()
	return pathStrVar.ToString(), nil
}

func putWMIProperty(disp *ole.IDispatch, name string, val interface{}) error {
	res, err := oleutil.PutProperty(disp, name, val)
	if res != nil {
		_ = res.Clear()
	}
	return err
}

func getWMIStringProperty(disp *ole.IDispatch, name string) (string, error) {
	v, err := oleutil.GetProperty(disp, name)
	if err != nil {
		return "", err
	}
	defer v.Clear()
	return v.ToString(), nil
}

func getWMIIntProperty(disp *ole.IDispatch, name string) (int64, error) {
	v, err := oleutil.GetProperty(disp, name)
	if err != nil {
		return 0, err
	}
	defer v.Clear()
	return variantToInt64(v)
}

func variantToInt64(v *ole.VARIANT) (int64, error) {
	if v == nil {
		return 0, fmt.Errorf("nil VARIANT")
	}
	switch val := v.Value().(type) {
	case int:
		return int64(val), nil
	case int8:
		return int64(val), nil
	case int16:
		return int64(val), nil
	case int32:
		return int64(val), nil
	case int64:
		return val, nil
	case uint:
		return int64(val), nil
	case uint8:
		return int64(val), nil
	case uint16:
		return int64(val), nil
	case uint32:
		return int64(val), nil
	case uint64:
		return int64(val), nil
	case string:
		return strconv.ParseInt(strings.TrimSpace(val), 10, 64)
	default:
		return 0, fmt.Errorf("unexpected VARIANT type %T (VT=0x%x)", val, v.VT)
	}
}
