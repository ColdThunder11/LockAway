package toolchain

import (
	"strings"
	"testing"
)

func TestResolveSpecsAndAliases(t *testing.T) {
	tools, err := ResolveSpecs([]string{"python", "nodejs@22.14.0", ".net@9.0", "py", "powershell7", "buildtools", "cargo", "jdk@25", "mvn"})
	if err != nil {
		t.Fatalf("ResolveSpecs: %v", err)
	}
	if len(tools) != 7 {
		t.Fatalf("expected 7 deduplicated tools, got %d: %+v", len(tools), tools)
	}
	if tools[0].Name != "python" || tools[0].Version != "3.12.10" || len(tools[0].Downloads) != 2 {
		t.Fatalf("unexpected python (expected python + uv): %+v", tools[0])
	}
	if tools[1].Name != "node" || tools[1].Version != "22.14.0" || len(tools[1].Downloads) != 2 {
		t.Fatalf("unexpected node (expected node + pnpm): %+v", tools[1])
	}
	if tools[2].Name != "dotnet" || tools[2].Version != "9.0.200" {
		t.Fatalf("unexpected dotnet: %+v", tools[2])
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
		t.Fatalf("unexpected java (expected jdk + maven): %+v", tools[6])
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
