package toolchain

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/coldthunder11/lockaway/pkg/types"
)

// CacheMountPath is the read-only path inside the provisioning container where host-cached
// installers and archives are mounted.
const CacheMountPath = `C:\lockaway-cache`

const (
	defaultPythonVersion = "3.15.3"
	defaultUVVersion     = "0.14.0"
	defaultNodeVersion   = "26.15.1"
	defaultPnpmVersion   = "12.31.0"
	defaultDotnetVersion = "10.0.405"
	defaultGitVersion    = "2.56.1.2"
	defaultGoVersion     = "1.27.5"
	defaultPwshVersion   = "7.6.11"
	defaultMSVCVersion   = "2022"
	defaultRustVersion   = "1.101.0"
	defaultJavaVersion   = "25"
	defaultMavenVersion  = "3.9.16"
)

// DownloadAsset describes a single official installer or archive cached on the host.
// When Kind == "vs2022-layout", DownloadCache prepares the official VS 2022 Build Tools offline layout.
type DownloadAsset struct {
	Label       string
	Kind        string
	Version     string
	DownloadURL string
	ArchiveName string
}

// ResolvedTool is a concrete tool installation plan with a resolved version, download assets,
// PowerShell installation script, PATH/env entries, and verification command.
type ResolvedTool struct {
	Name          string
	Version       string
	Spec          string // e.g. "python@3.12.10"
	Downloads     []DownloadAsset
	InstallDir    string
	PathEntries   []string
	EnvVars       map[string]string
	InstallScript string
	VerifyCommand string
}

type recipeBuilder struct {
	info  types.ToolRecipeInfo
	build func(version string) (ResolvedTool, error)
}

var builtinRecipes = map[string]recipeBuilder{
	"python": {
		info: types.ToolRecipeInfo{
			Name:           "python",
			DefaultVersion: defaultPythonVersion,
			Description:    fmt.Sprintf("Python 3 (x64) with pip, venv, and uv (%s)", defaultUVVersion),
			InstallDir:     `C:\tools\python`,
			VerifyCommand:  `python --version; pip --version; uv --version`,
		},
		build: func(version string) (ResolvedTool, error) {
			if version == "" {
				version = defaultPythonVersion
			}
			pyFile := fmt.Sprintf("python-%s-amd64.exe", version)
			pyInstaller := filepath.Join(CacheMountPath, pyFile)

			uvFile := fmt.Sprintf("uv-%s-x86_64-pc-windows-msvc.zip", defaultUVVersion)
			uvArchive := filepath.Join(CacheMountPath, uvFile)

			script := fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.IO.Compression.FileSystem
$installer = '%s'
$target = 'C:\tools\python'
New-Item -ItemType Directory -Force -Path $target | Out-Null
$args = @('/quiet', 'InstallAllUsers=1', "TargetDir=$target", 'PrependPath=1', 'Include_test=0', 'Include_doc=0', 'Include_tcltk=0', 'Include_launcher=0', 'Include_pip=1', 'CompileAll=0')
$p = Start-Process -FilePath $installer -ArgumentList $args -Wait -PassThru
if ($p.ExitCode -ne 0) {
    throw "Python installer failed with exit code $($p.ExitCode)"
}

# Bundle uv (uv.exe / uvx.exe) into C:\tools\python\Scripts
$uvStaging = 'C:\tools\_staging_uv'
if (Test-Path $uvStaging) { Remove-Item -Recurse -Force $uvStaging }
[System.IO.Compression.ZipFile]::ExtractToDirectory('%s', $uvStaging)
$scriptsDir = Join-Path $target 'Scripts'
New-Item -ItemType Directory -Force -Path $scriptsDir | Out-Null
Get-ChildItem -Path $uvStaging -Recurse -Filter '*.exe' | ForEach-Object {
    Copy-Item -Path $_.FullName -Destination (Join-Path $scriptsDir $_.Name) -Force
}
Remove-Item -Recurse -Force $uvStaging
`, pyInstaller, uvArchive)

			return ResolvedTool{
				Name:    "python",
				Version: version,
				Spec:    fmt.Sprintf("python@%s+uv@%s", version, defaultUVVersion),
				Downloads: []DownloadAsset{
					{
						Label:       "python@" + version,
						DownloadURL: fmt.Sprintf("https://www.python.org/ftp/python/%s/%s", version, pyFile),
						ArchiveName: pyFile,
					},
					{
						Label:       "uv@" + defaultUVVersion,
						DownloadURL: fmt.Sprintf("https://github.com/astral-sh/uv/releases/download/%s/uv-x86_64-pc-windows-msvc.zip", defaultUVVersion),
						ArchiveName: uvFile,
					},
				},
				InstallDir:    `C:\tools\python`,
				PathEntries:   []string{`C:\tools\python`, `C:\tools\python\Scripts`},
				EnvVars:       map[string]string{"PYTHONUTF8": "1", "PIP_DISABLE_PIP_VERSION_CHECK": "1"},
				InstallScript: script,
				VerifyCommand: `python --version; pip --version; uv --version`,
			}, nil
		},
	},
	"node": {
		info: types.ToolRecipeInfo{
			Name:           "node",
			DefaultVersion: defaultNodeVersion,
			Description:    fmt.Sprintf("Node.js LTS (x64) with npm, npx, and pnpm (%s)", defaultPnpmVersion),
			InstallDir:     `C:\tools\node`,
			VerifyCommand:  `node --version; npm --version; pnpm --version`,
		},
		build: func(version string) (ResolvedTool, error) {
			if version == "" {
				version = defaultNodeVersion
			}
			version = strings.TrimPrefix(version, "v")
			nodeFile := fmt.Sprintf("node-v%s-win-x64.zip", version)
			nodeArchive := filepath.Join(CacheMountPath, nodeFile)
			innerDir := fmt.Sprintf("node-v%s-win-x64", version)

			pnpmFile := fmt.Sprintf("pnpm-v%s-win32-x64.zip", defaultPnpmVersion)
			pnpmArchive := filepath.Join(CacheMountPath, pnpmFile)

			script := fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.IO.Compression.FileSystem
$staging = 'C:\tools\_staging_node'
$target = 'C:\tools\node'
if (Test-Path $staging) { Remove-Item -Recurse -Force $staging }
if (Test-Path $target) { Remove-Item -Recurse -Force $target }
New-Item -ItemType Directory -Force -Path 'C:\tools' | Out-Null
[System.IO.Compression.ZipFile]::ExtractToDirectory('%s', $staging)
Move-Item -Path (Join-Path $staging '%s') -Destination $target
Remove-Item -Recurse -Force $staging

# Bundle standalone pnpm into C:\tools\pnpm
$pnpmStaging = 'C:\tools\_staging_pnpm'
$pnpmTarget = 'C:\tools\pnpm'
if (Test-Path $pnpmStaging) { Remove-Item -Recurse -Force $pnpmStaging }
if (Test-Path $pnpmTarget) { Remove-Item -Recurse -Force $pnpmTarget }
[System.IO.Compression.ZipFile]::ExtractToDirectory('%s', $pnpmStaging)
$pnpmExe = Get-ChildItem -Path $pnpmStaging -Recurse -Filter 'pnpm.exe' | Select-Object -First 1
if (-not $pnpmExe) {
    throw "pnpm.exe not found inside %s"
}
Move-Item -Path $pnpmExe.Directory.FullName -Destination $pnpmTarget
if (Test-Path $pnpmStaging) { Remove-Item -Recurse -Force $pnpmStaging }
`, nodeArchive, innerDir, pnpmArchive, pnpmFile)

			return ResolvedTool{
				Name:    "node",
				Version: version,
				Spec:    fmt.Sprintf("node@%s+pnpm@%s", version, defaultPnpmVersion),
				Downloads: []DownloadAsset{
					{
						Label:       "node@" + version,
						DownloadURL: fmt.Sprintf("https://nodejs.org/dist/v%s/%s", version, nodeFile),
						ArchiveName: nodeFile,
					},
					{
						Label:       "pnpm@" + defaultPnpmVersion,
						DownloadURL: fmt.Sprintf("https://github.com/pnpm/pnpm/releases/download/v%s/pnpm-win32-x64.zip", defaultPnpmVersion),
						ArchiveName: pnpmFile,
					},
				},
				InstallDir:    `C:\tools\node`,
				PathEntries:   []string{`C:\tools\node`, `C:\tools\pnpm`},
				EnvVars:       map[string]string{"PNPM_HOME": `C:\tools\pnpm`},
				InstallScript: script,
				VerifyCommand: `node --version; npm --version; pnpm --version`,
			}, nil
		},
	},
	"dotnet": {
		info: types.ToolRecipeInfo{
			Name:           "dotnet",
			DefaultVersion: defaultDotnetVersion,
			Description:    ".NET SDK (x64) with CLI and runtime (default: .NET 10 LTS; supports e.g. dotnet@10, dotnet@11, dotnet@9, dotnet@8)",
			InstallDir:     `C:\tools\dotnet`,
			VerifyCommand:  `dotnet --version`,
		},
		build: func(version string) (ResolvedTool, error) {
			switch strings.TrimSpace(version) {
			case "", "10", "10.0":
				version = defaultDotnetVersion
			case "11", "11.0":
				version = "11.0.101"
			case "9", "9.0":
				version = "9.0.321"
			case "8", "8.0":
				version = "8.0.428"
			}
			fileName := fmt.Sprintf("dotnet-sdk-%s-win-x64.zip", version)
			archive := filepath.Join(CacheMountPath, fileName)
			script := fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.IO.Compression.FileSystem
$target = 'C:\tools\dotnet'
if (Test-Path $target) { Remove-Item -Recurse -Force $target }
New-Item -ItemType Directory -Force -Path $target | Out-Null
[System.IO.Compression.ZipFile]::ExtractToDirectory('%s', $target)
`, archive)
			return ResolvedTool{
				Name:    "dotnet",
				Version: version,
				Spec:    "dotnet@" + version,
				Downloads: []DownloadAsset{
					{
						Label:       "dotnet@" + version,
						DownloadURL: fmt.Sprintf("https://builds.dotnet.microsoft.com/dotnet/Sdk/%s/%s", version, fileName),
						ArchiveName: fileName,
					},
				},
				InstallDir:  `C:\tools\dotnet`,
				PathEntries: []string{`C:\tools\dotnet`},
				EnvVars: map[string]string{
					"DOTNET_ROOT":                       `C:\tools\dotnet`,
					"DOTNET_CLI_TELEMETRY_OPTOUT":       "1",
					"DOTNET_NOLOGO":                     "1",
					"DOTNET_SKIP_FIRST_TIME_EXPERIENCE": "1",
				},
				InstallScript: script,
				VerifyCommand: `dotnet --version`,
			}, nil
		},
	},
	"git": {
		info: types.ToolRecipeInfo{
			Name:           "git",
			DefaultVersion: defaultGitVersion,
			Description:    "Git for Windows (x64) official installer with Git CLI and Git Bash (bash.exe)",
			InstallDir:     `C:\tools\git`,
			VerifyCommand:  `git --version; bash --version`,
		},
		build: func(version string) (ResolvedTool, error) {
			if version == "" {
				version = defaultGitVersion
			}
			version = strings.TrimPrefix(version, "v")
			fileName := fmt.Sprintf("Git-%s-64-bit.exe", version)
			tag := fmt.Sprintf("v%s.windows.1", version)
			if strings.Count(version, ".") == 3 {
				lastDot := strings.LastIndex(version, ".")
				tag = fmt.Sprintf("v%s.windows.%s", version[:lastDot], version[lastDot+1:])
			}
			installer := filepath.Join(CacheMountPath, fileName)
			script := fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
$target = 'C:\tools\git'
if (Test-Path $target) { Remove-Item -Recurse -Force $target }
# Git for Windows' Inno Setup CanWriteToDirectory check silently falls back to
# %%LOCALAPPDATA%%\Programs\Git when two or more parent directories do not exist yet.
New-Item -ItemType Directory -Force -Path 'C:\tools' | Out-Null
$p = Start-Process -FilePath '%s' -ArgumentList '/VERYSILENT','/NORESTART','/NOCANCEL','/SP-','/NOICONS','/CLOSEAPPLICATIONS','/ALLUSERS','/DIR=C:\tools\git' -Wait -PassThru
if ($p.ExitCode -ne 0) { throw "Git for Windows installer failed with exit code $($p.ExitCode)" }
if (-not (Test-Path 'C:\tools\git\cmd\git.exe')) { throw 'Git for Windows install did not produce C:\tools\git\cmd\git.exe' }
if (-not (Test-Path 'C:\tools\git\bin\bash.exe')) { throw 'Git for Windows install did not produce C:\tools\git\bin\bash.exe' }
`, installer)
			return ResolvedTool{
				Name:    "git",
				Version: version,
				Spec:    "git@" + version,
				Downloads: []DownloadAsset{
					{
						Label:       "git@" + version,
						DownloadURL: fmt.Sprintf("https://github.com/git-for-windows/git/releases/download/%s/%s", tag, fileName),
						ArchiveName: fileName,
					},
				},
				InstallDir:    `C:\tools\git`,
				PathEntries:   []string{`C:\tools\git\cmd`, `C:\tools\git\bin`},
				InstallScript: script,
				VerifyCommand: `git --version; bash --version`,
			}, nil
		},
	},
	"go": {
		info: types.ToolRecipeInfo{
			Name:           "go",
			DefaultVersion: defaultGoVersion,
			Description:    "Go toolchain (x64)",
			InstallDir:     `C:\tools\go`,
			VerifyCommand:  `go version`,
		},
		build: func(version string) (ResolvedTool, error) {
			if version == "" {
				version = defaultGoVersion
			}
			version = strings.TrimPrefix(version, "go")
			fileName := fmt.Sprintf("go%s.windows-amd64.zip", version)
			archive := filepath.Join(CacheMountPath, fileName)
			script := fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.IO.Compression.FileSystem
$staging = 'C:\tools\_staging_go'
$target = 'C:\tools\go'
if (Test-Path $staging) { Remove-Item -Recurse -Force $staging }
if (Test-Path $target) { Remove-Item -Recurse -Force $target }
New-Item -ItemType Directory -Force -Path 'C:\tools' | Out-Null
[System.IO.Compression.ZipFile]::ExtractToDirectory('%s', $staging)
Move-Item -Path (Join-Path $staging 'go') -Destination $target
Remove-Item -Recurse -Force $staging
`, archive)
			return ResolvedTool{
				Name:    "go",
				Version: version,
				Spec:    "go@" + version,
				Downloads: []DownloadAsset{
					{
						Label:       "go@" + version,
						DownloadURL: fmt.Sprintf("https://go.dev/dl/%s", fileName),
						ArchiveName: fileName,
					},
				},
				InstallDir:    `C:\tools\go`,
				PathEntries:   []string{`C:\tools\go\bin`},
				EnvVars:       map[string]string{"GOROOT": `C:\tools\go`, "GOPATH": `C:\gopath`},
				InstallScript: script,
				VerifyCommand: `go version`,
			}, nil
		},
	},
	"pwsh": {
		info: types.ToolRecipeInfo{
			Name:           "pwsh",
			DefaultVersion: defaultPwshVersion,
			Description:    "PowerShell 7 (x64) portable CLI (pwsh.exe)",
			InstallDir:     `C:\tools\pwsh`,
			VerifyCommand:  `pwsh --version`,
		},
		build: func(version string) (ResolvedTool, error) {
			if version == "" {
				version = defaultPwshVersion
			}
			version = strings.TrimPrefix(version, "v")
			fileName := fmt.Sprintf("PowerShell-%s-win-x64.zip", version)
			archive := filepath.Join(CacheMountPath, fileName)
			script := fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.IO.Compression.FileSystem
$target = 'C:\tools\pwsh'
if (Test-Path $target) { Remove-Item -Recurse -Force $target }
New-Item -ItemType Directory -Force -Path $target | Out-Null
[System.IO.Compression.ZipFile]::ExtractToDirectory('%s', $target)
`, archive)
			return ResolvedTool{
				Name:    "pwsh",
				Version: version,
				Spec:    "pwsh@" + version,
				Downloads: []DownloadAsset{
					{
						Label:       "pwsh@" + version,
						DownloadURL: fmt.Sprintf("https://github.com/PowerShell/PowerShell/releases/download/v%s/%s", version, fileName),
						ArchiveName: fileName,
					},
				},
				InstallDir:  `C:\tools\pwsh`,
				PathEntries: []string{`C:\tools\pwsh`},
				EnvVars: map[string]string{
					"POWERSHELL_TELEMETRY_OPTOUT": "1",
					"POWERSHELL_UPDATECHECK":      "Off",
				},
				InstallScript: script,
				VerifyCommand: `pwsh --version`,
			}, nil
		},
	},
	"msvc": {
		info: types.ToolRecipeInfo{
			Name:           "msvc",
			DefaultVersion: defaultMSVCVersion,
			Description:    "Visual Studio 2022 Build Tools (MSVC v143 14.44 + MSBuild + Windows 11 SDK 26100 + vswhere; supports Python, Node node-gyp, and Rust)",
			InstallDir:     `C:\BuildTools`,
			VerifyCommand:  `cmd /c "cl 2>&1" | Select-Object -First 1; msbuild -version -nologo`,
		},
		build: func(version string) (ResolvedTool, error) {
			if version == "" || version == "17" || version == "14.44" || version == "v143" {
				version = defaultMSVCVersion
			}
			layoutDirName := "vs2022-buildtools-layout"
			layoutMount := filepath.Join(CacheMountPath, layoutDirName)
			script := fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
$layoutDir = '%s'
$certDir = Join-Path $layoutDir 'certificates'
if (Test-Path -LiteralPath $certDir) {
    Get-ChildItem -LiteralPath $certDir -Filter '*.cer' -File | ForEach-Object {
        & certutil.exe -addstore -f Root $_.FullName | Out-Null
    }
    $rootCertDir = Join-Path $certDir 'root'
    if (Test-Path -LiteralPath $rootCertDir) {
        Get-ChildItem -LiteralPath $rootCertDir -Filter '*.cer' -File | ForEach-Object {
            & certutil.exe -addstore -f Root $_.FullName | Out-Null
        }
    }
    $caCertDir = Join-Path $certDir 'ca'
    if (Test-Path -LiteralPath $caCertDir) {
        Get-ChildItem -LiteralPath $caCertDir -Filter '*.cer' -File | ForEach-Object {
            & certutil.exe -addstore -f CA $_.FullName | Out-Null
        }
    }
}
$setup = Join-Path $layoutDir 'vs_setup.exe'
if (-not (Test-Path -LiteralPath $setup)) {
    $setup = Join-Path $layoutDir 'vs_buildtools.exe'
}
if (-not (Test-Path -LiteralPath $setup)) {
    throw "VS 2022 offline layout setup not found under: $layoutDir"
}
$args = @(
    '--noweb', '--noUpdateInstaller', '--quiet', '--wait', '--norestart', '--nocache',
    '--installPath', 'C:\BuildTools',
    '--add', 'Microsoft.VisualStudio.Workload.VCTools',
    '--add', 'Microsoft.VisualStudio.Component.VC.Tools.x86.x64',
    '--add', 'Microsoft.VisualStudio.Component.Windows11SDK.26100',
    '--addProductLang', 'en-US'
)
$p = Start-Process -FilePath $setup -ArgumentList $args -WorkingDirectory $layoutDir -Wait -PassThru
if ($p.ExitCode -ne 0 -and $p.ExitCode -ne 3010) {
    $nl = [Environment]::NewLine
    $logs = @()
    foreach ($logFile in (Get-ChildItem -Path $env:TEMP -Filter 'dd_*.log' -ErrorAction SilentlyContinue | Sort-Object LastWriteTime -Descending | Select-Object -First 3)) {
        $tail = (Get-Content -LiteralPath $logFile.FullName -Tail 30 -ErrorAction SilentlyContinue) -join $nl
        $logs += "=== $($logFile.Name) ===" + $nl + $tail
    }
    $logText = $logs -join $nl
    throw ("VS 2022 Build Tools installer failed with exit code $($p.ExitCode)" + $nl + $logText)
}

$vcDir = Get-ChildItem -Path 'C:\BuildTools\VC\Tools\MSVC' -Directory | Sort-Object Name -Descending | Select-Object -First 1
if (-not $vcDir) { throw 'MSVC toolset directory not found under C:\BuildTools\VC\Tools\MSVC' }
$vcRoot = $vcDir.FullName
$vcBin = Join-Path $vcRoot 'bin\Hostx64\x64'
$vcInc = Join-Path $vcRoot 'include'
$vcLib = Join-Path $vcRoot 'lib\x64'

$msbuildBin = 'C:\BuildTools\MSBuild\Current\Bin'
$vsInstallerDir = 'C:\Program Files (x86)\Microsoft Visual Studio\Installer'

$sdkRoot = 'C:\Program Files (x86)\Windows Kits\10'
$sdkIncDir = Get-ChildItem -Path (Join-Path $sdkRoot 'Include') -Directory | Sort-Object Name -Descending | Select-Object -First 1
if (-not $sdkIncDir) { throw 'Windows SDK Include directory not found' }
$sdkVer = $sdkIncDir.Name
$sdkBin = Join-Path $sdkRoot ("bin\" + $sdkVer + "\x64")
$sdkIncBase = Join-Path $sdkRoot ("Include\" + $sdkVer)
$sdkLibBase = Join-Path $sdkRoot ("Lib\" + $sdkVer)

$regPath = 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment'
$curPath = (Get-ItemProperty -Path $regPath -Name Path).Path
$parts = @($curPath -split ';' | Where-Object { $_ -ne '' })
foreach ($pItem in @($vcBin, $msbuildBin, $sdkBin, $vsInstallerDir)) {
    if ((Test-Path -LiteralPath $pItem) -and -not ($parts | Where-Object { $_.TrimEnd('\') -ieq $pItem.TrimEnd('\') })) {
        $parts += $pItem
    }
}
$newPath = $parts -join ';'
Set-ItemProperty -Path $regPath -Name Path -Value $newPath
$env:Path = $newPath

$inc = (@($vcInc, (Join-Path $sdkIncBase 'ucrt'), (Join-Path $sdkIncBase 'um'), (Join-Path $sdkIncBase 'shared')) -join ';')
$lib = (@($vcLib, (Join-Path $sdkLibBase 'ucrt\x64'), (Join-Path $sdkLibBase 'um\x64')) -join ';')
[Environment]::SetEnvironmentVariable('INCLUDE', $inc, 'Machine')
[Environment]::SetEnvironmentVariable('LIB', $lib, 'Machine')
[Environment]::SetEnvironmentVariable('VCToolsInstallDir', ($vcRoot + '\'), 'Machine')
[Environment]::SetEnvironmentVariable('WindowsSdkDir', ($sdkRoot + '\'), 'Machine')
[Environment]::SetEnvironmentVariable('WindowsSDKVersion', ($sdkVer + '\'), 'Machine')
[Environment]::SetEnvironmentVariable('DISTUTILS_USE_SDK', '1', 'Machine')
[Environment]::SetEnvironmentVariable('MSSdk', '1', 'Machine')
[Environment]::SetEnvironmentVariable('GYP_MSVS_VERSION', '2022', 'Machine')
[Environment]::SetEnvironmentVariable('npm_config_msvs_version', '2022', 'Machine')

# Clean temporary installer artifacts inside container to keep committed layer lean.
foreach ($tmp in @('C:\Windows\Temp\*', "$env:TEMP\*")) {
    Remove-Item -Path $tmp -Recurse -Force -ErrorAction SilentlyContinue
}
`, layoutMount)
			return ResolvedTool{
				Name:    "msvc",
				Version: version,
				Spec:    "msvc@vs2022-v143",
				Downloads: []DownloadAsset{
					{
						Label:       "msvc@vs2022",
						Kind:        "vs2022-layout",
						Version:     version,
						ArchiveName: layoutDirName,
					},
				},
				InstallDir:    `C:\BuildTools`,
				InstallScript: script,
				VerifyCommand: `cmd /c "cl 2>&1" | Select-Object -First 1; msbuild -version -nologo`,
			}, nil
		},
	},
	"rust": {
		info: types.ToolRecipeInfo{
			Name:           "rust",
			DefaultVersion: defaultRustVersion,
			Description:    "Rust toolchain (rustc, cargo, clippy, rustfmt, x86_64-pc-windows-msvc)",
			InstallDir:     `C:\tools\rust`,
			VerifyCommand:  `rustc --version; cargo --version`,
		},
		build: func(version string) (ResolvedTool, error) {
			if version == "" {
				version = defaultRustVersion
			}
			version = strings.TrimPrefix(version, "v")
			fileName := fmt.Sprintf("rust-%s-x86_64-pc-windows-msvc.tar.gz", version)
			archive := filepath.Join(CacheMountPath, fileName)
			innerDir := fmt.Sprintf("rust-%s-x86_64-pc-windows-msvc", version)
			script := fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
$staging = 'C:\tools\_staging_rust'
$target = 'C:\tools\rust'
if (Test-Path $staging) { Remove-Item -Recurse -Force $staging }
if (Test-Path $target) { Remove-Item -Recurse -Force $target }
New-Item -ItemType Directory -Force -Path $staging | Out-Null
New-Item -ItemType Directory -Force -Path $target | Out-Null
New-Item -ItemType Directory -Force -Path 'C:\cargo\bin' | Out-Null

tar.exe -xzf '%s' -C $staging
if ($LASTEXITCODE -ne 0) {
    throw "tar extraction failed for Rust archive (exit=$LASTEXITCODE)"
}
$root = Join-Path $staging '%s'
$components = @('rustc', 'cargo', 'rust-std-x86_64-pc-windows-msvc', 'clippy-preview', 'rustfmt-preview')
foreach ($comp in $components) {
    $compDir = Join-Path $root $comp
    if (Test-Path $compDir) {
        Get-ChildItem -Path $compDir -Directory | ForEach-Object {
            Copy-Item -Path $_.FullName -Destination $target -Recurse -Force
        }
    }
}
Remove-Item -Recurse -Force $staging
`, archive, innerDir)
			return ResolvedTool{
				Name:    "rust",
				Version: version,
				Spec:    "rust@" + version,
				Downloads: []DownloadAsset{
					{
						Label:       "rust@" + version,
						DownloadURL: fmt.Sprintf("https://static.rust-lang.org/dist/%s", fileName),
						ArchiveName: fileName,
					},
				},
				InstallDir:  `C:\tools\rust`,
				PathEntries: []string{`C:\tools\rust\bin`, `C:\cargo\bin`},
				EnvVars: map[string]string{
					"CARGO_HOME":  `C:\cargo`,
					"RUSTUP_HOME": `C:\rustup`,
				},
				InstallScript: script,
				VerifyCommand: `rustc --version; cargo --version`,
			}, nil
		},
	},
	"java": {
		info: types.ToolRecipeInfo{
			Name:           "java",
			DefaultVersion: defaultJavaVersion,
			Description:    fmt.Sprintf("Microsoft Build of OpenJDK (x64) with javac and Apache Maven (%s); supports e.g. java@17, java@21, java@25", defaultMavenVersion),
			InstallDir:     `C:\tools\java`,
			VerifyCommand:  `(cmd /c "java -version 2>&1" | Select-Object -Index 0); javac -version; (mvn -version | Select-Object -Index 0)`,
		},
		build: func(version string) (ResolvedTool, error) {
			v := strings.TrimSpace(strings.TrimPrefix(strings.ToLower(version), "jdk"))
			v = strings.TrimPrefix(v, "-")
			if v == "" {
				v = defaultJavaVersion
			}
			jdkFile := fmt.Sprintf("microsoft-jdk-%s-windows-x64.zip", v)
			jdkArchive := filepath.Join(CacheMountPath, jdkFile)

			mvnFile := fmt.Sprintf("apache-maven-%s-bin.zip", defaultMavenVersion)
			mvnArchive := filepath.Join(CacheMountPath, mvnFile)

			script := fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.IO.Compression.FileSystem

$jdkStaging = 'C:\tools\_staging_java'
$jdkTarget = 'C:\tools\java'
if (Test-Path $jdkStaging) { Remove-Item -Recurse -Force $jdkStaging }
if (Test-Path $jdkTarget) { Remove-Item -Recurse -Force $jdkTarget }
New-Item -ItemType Directory -Force -Path $jdkStaging | Out-Null
[System.IO.Compression.ZipFile]::ExtractToDirectory('%s', $jdkStaging)
$jdkInner = Get-ChildItem -Path $jdkStaging -Directory | Where-Object { Test-Path (Join-Path $_.FullName 'bin\java.exe') } | Select-Object -First 1
if (-not $jdkInner) { throw "JDK root containing bin\java.exe not found in archive" }
Move-Item -Path $jdkInner.FullName -Destination $jdkTarget
Remove-Item -Recurse -Force $jdkStaging

$mvnStaging = 'C:\tools\_staging_maven'
$mvnTarget = 'C:\tools\maven'
if (Test-Path $mvnStaging) { Remove-Item -Recurse -Force $mvnStaging }
if (Test-Path $mvnTarget) { Remove-Item -Recurse -Force $mvnTarget }
New-Item -ItemType Directory -Force -Path $mvnStaging | Out-Null
[System.IO.Compression.ZipFile]::ExtractToDirectory('%s', $mvnStaging)
$mvnInner = Get-ChildItem -Path $mvnStaging -Directory | Where-Object { Test-Path (Join-Path $_.FullName 'bin\mvn.cmd') } | Select-Object -First 1
if (-not $mvnInner) { throw "Maven root containing bin\mvn.cmd not found in archive" }
Move-Item -Path $mvnInner.FullName -Destination $mvnTarget
Remove-Item -Recurse -Force $mvnStaging
`, jdkArchive, mvnArchive)
			return ResolvedTool{
				Name:    "java",
				Version: v,
				Spec:    fmt.Sprintf("java@%s+maven@%s", v, defaultMavenVersion),
				Downloads: []DownloadAsset{
					{
						Label:       "java@" + v,
						DownloadURL: fmt.Sprintf("https://aka.ms/download-jdk/%s", jdkFile),
						ArchiveName: jdkFile,
					},
					{
						Label:       "maven@" + defaultMavenVersion,
						DownloadURL: fmt.Sprintf("https://archive.apache.org/dist/maven/maven-3/%s/binaries/%s", defaultMavenVersion, mvnFile),
						ArchiveName: mvnFile,
					},
				},
				InstallDir:  `C:\tools\java`,
				PathEntries: []string{`C:\tools\java\bin`, `C:\tools\maven\bin`},
				EnvVars: map[string]string{
					"JAVA_HOME":  `C:\tools\java`,
					"MAVEN_HOME": `C:\tools\maven`,
					"M2_HOME":    `C:\tools\maven`,
				},
				InstallScript: script,
				VerifyCommand: `(cmd /c "java -version 2>&1" | Select-Object -Index 0); javac -version; (mvn -version | Select-Object -Index 0)`,
			}, nil
		},
	},
}

// Aliases map common shorthands to canonical recipe names.
var toolAliases = map[string]string{
	"py":          "python",
	"python3":     "python",
	"nodejs":      "node",
	"npm":         "node",
	"pnpm":        "node",
	"uv":          "python",
	".net":        "dotnet",
	"dotnet8":     "dotnet",
	"dotnet9":     "dotnet",
	"dotnet10":    "dotnet",
	"dotnet11":    "dotnet",
	"golang":      "go",
	"powershell":  "pwsh",
	"powershell7": "pwsh",
	"ps7":         "pwsh",
	"pwsh7":       "pwsh",
	"vs":          "msvc",
	"cl":          "msvc",
	"cpp":         "msvc",
	"buildtools":  "msvc",
	"vsbuildtools": "msvc",
	"rustc":       "rust",
	"cargo":       "rust",
	"jdk":         "java",
	"openjdk":     "java",
	"maven":       "java",
	"mvn":         "java",
}

// ListRecipes returns metadata for all built-in dev tool recipes sorted by name.
func ListRecipes() []types.ToolRecipeInfo {
	out := make([]types.ToolRecipeInfo, 0, len(builtinRecipes))
	for _, r := range builtinRecipes {
		out = append(out, r.info)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

// ResolveSpecs resolves tool spec strings (e.g. "python", "node@22.14.0", ".net@9.0")
// into deduplicated ResolvedTool entries.
func ResolveSpecs(specs []string) ([]ResolvedTool, error) {
	seen := make(map[string]bool)
	resolved := make([]ResolvedTool, 0, len(specs))

	for _, raw := range specs {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		namePart := trimmed
		versionPart := ""
		if idx := strings.IndexAny(trimmed, "@=:"); idx >= 0 {
			namePart = strings.TrimSpace(trimmed[:idx])
			versionPart = strings.TrimSpace(trimmed[idx+1:])
		}
		key := strings.ToLower(namePart)
		if canonical, ok := toolAliases[key]; ok {
			key = canonical
		}
		builder, ok := builtinRecipes[key]
		if !ok {
			return nil, fmt.Errorf("unsupported tool %q (supported: python, node, dotnet, git, go, pwsh, java, msvc, rust)", raw)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		tool, err := builder.build(versionPart)
		if err != nil {
			return nil, err
		}
		resolved = append(resolved, tool)
	}
	return resolved, nil
}

// BuildMachineEnvScript generates a PowerShell snippet that persistently updates the
// container's Machine PATH and environment variables in the Windows registry hive
// (so every future container started from the committed image layer inherits them).
func BuildMachineEnvScript(tools []ResolvedTool) string {
	var pathEntries []string
	envVars := make(map[string]string)

	for _, t := range tools {
		pathEntries = append(pathEntries, t.PathEntries...)
		for k, v := range t.EnvVars {
			envVars[k] = v
		}
	}

	var b strings.Builder
	b.WriteString("$ErrorActionPreference = 'Stop'\n")
	if len(pathEntries) > 0 {
		quoted := make([]string, len(pathEntries))
		for i, p := range pathEntries {
			quoted[i] = "'" + strings.ReplaceAll(p, "'", "''") + "'"
		}
		b.WriteString("$regPath = 'HKLM:\\SYSTEM\\CurrentControlSet\\Control\\Session Manager\\Environment'\n")
		b.WriteString("$cur = (Get-ItemProperty -Path $regPath -Name Path).Path\n")
		b.WriteString("$parts = @($cur -split ';' | Where-Object { $_ -ne '' })\n")
		fmt.Fprintf(&b, "$add = @(%s)\n", strings.Join(quoted, ", "))
		b.WriteString("foreach ($p in $add) {\n")
		b.WriteString("    if (-not ($parts | Where-Object { $_.TrimEnd('\\') -ieq $p.TrimEnd('\\') })) {\n")
		b.WriteString("        $parts += $p\n")
		b.WriteString("    }\n")
		b.WriteString("}\n")
		b.WriteString("$newPath = $parts -join ';'\n")
		b.WriteString("Set-ItemProperty -Path $regPath -Name Path -Value $newPath\n")
		b.WriteString("$env:Path = $newPath\n")
	}

	keys := make([]string, 0, len(envVars))
	for k := range envVars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := strings.ReplaceAll(envVars[k], "'", "''")
		fmt.Fprintf(&b, "[Environment]::SetEnvironmentVariable('%s', '%s', 'Machine')\n", k, v)
		fmt.Fprintf(&b, "$env:%s = '%s'\n", k, v)
	}
	return b.String()
}
