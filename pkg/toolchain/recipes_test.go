package toolchain

import (
	"strings"
	"testing"
)

func TestResolveSpecsAndAliases(t *testing.T) {
	tools, err := ResolveSpecs([]string{"python", "nodejs@26.15.1", ".net@11", "py", "powershell7", "buildtools", "cargo", "jdk", "mvn", "git", "go"})
	if err != nil {
		t.Fatalf("ResolveSpecs: %v", err)
	}
	if len(tools) != 9 {
		t.Fatalf("expected 9 deduplicated tools, got %d: %+v", len(tools), tools)
	}
	if tools[0].Name != "python" || tools[0].Version != defaultPythonVersion || len(tools[0].Downloads) != 2 {
		t.Fatalf("unexpected python (expected python + uv): %+v", tools[0])
	}
	if tools[1].Name != "node" || tools[1].Version != "26.15.1" || len(tools[1].Downloads) != 2 {
		t.Fatalf("unexpected node (expected node + pnpm): %+v", tools[1])
	}
	if tools[2].Name != "dotnet" || tools[2].Version != "11.0.101" {
		t.Fatalf("unexpected dotnet@11: %+v", tools[2])
	}
	if tools[3].Name != "pwsh" || tools[3].Version != defaultPwshVersion {
		t.Fatalf("unexpected pwsh: %+v", tools[3])
	}
	if tools[4].Name != "msvc" || tools[4].Version != defaultMSVCVersion || tools[4].Downloads[0].Kind != "vs2022-layout" {
		t.Fatalf("unexpected msvc: %+v", tools[4])
	}
	if tools[5].Name != "rust" || tools[5].Version != defaultRustVersion {
		t.Fatalf("unexpected rust: %+v", tools[5])
	}
	if tools[6].Name != "java" || tools[6].Version != "25" || len(tools[6].Downloads) != 2 {
		t.Fatalf("unexpected java (expected jdk@25 + maven): %+v", tools[6])
	}
	if tools[7].Name != "git" || tools[7].Version != defaultGitVersion || !strings.Contains(tools[7].Downloads[0].DownloadURL, "v2.56.1.windows.2/Git-2.56.1.2-64-bit.exe") {
		t.Fatalf("unexpected git: %+v", tools[7])
	}
	if tools[8].Name != "go" || tools[8].Version != defaultGoVersion {
		t.Fatalf("unexpected go: %+v", tools[8])
	}

	// Verify .NET default (10 LTS) and version shortcuts (8, 9, 10, 11) plus 3-part Git tag URL.
	for _, tc := range []struct {
		spec string
		want string
	}{
		{"dotnet", "10.0.405"},
		{"dotnet@10", "10.0.405"},
		{"dotnet@10.0", "10.0.405"},
		{"dotnet@11.0", "11.0.101"},
		{"dotnet@9.0", "9.0.321"},
		{"dotnet@8", "8.0.428"},
	} {
		got, err := ResolveSpecs([]string{tc.spec})
		if err != nil || len(got) != 1 || got[0].Version != tc.want {
			t.Fatalf("ResolveSpecs(%q): got=%+v err=%v want=%q", tc.spec, got, err, tc.want)
		}
	}
	git3, err := ResolveSpecs([]string{"git@2.48.1"})
	if err != nil || !strings.Contains(git3[0].Downloads[0].DownloadURL, "v2.48.1.windows.1/Git-2.48.1-64-bit.exe") {
		t.Fatalf("unexpected 3-part git URL: %+v err=%v", git3, err)
	}

	if _, err := ResolveSpecs([]string{"unknown-tool"}); err == nil {
		t.Fatal("expected error for unknown tool")
	}
}

func TestBuildMachineEnvScript(t *testing.T) {
	tools, err := ResolveSpecs([]string{"python", "node", "dotnet", "java"})
	if err != nil {
		t.Fatal(err)
	}
	script := BuildMachineEnvScript(tools)
	for _, want := range []string{
		`C:\tools\python`,
		`C:\tools\node`,
		`C:\tools\dotnet`,
		`C:\tools\java\bin`,
		`C:\tools\maven\bin`,
		`DOTNET_ROOT`,
		`PYTHONUTF8`,
		`JAVA_HOME`,
		`MAVEN_HOME`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("script missing %q:\n%s", want, script)
		}
	}
}
