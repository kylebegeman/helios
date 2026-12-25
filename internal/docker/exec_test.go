package docker

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestExecNamesEnvironmentVariablesWithoutTheirValues(t *testing.T) {
	args := execArgs("bedrock-loom-postgres", map[string]string{"PGPASSWORD": "hunter2", "B": "x"}, true, []string{"psql", "-c", "select 1"})
	want := []string{"exec", "-i", "-e", "B", "-e", "PGPASSWORD", "bedrock-loom-postgres", "psql", "-c", "select 1"}
	if !slices.Equal(args, want) {
		t.Fatalf("args %v, want %v", args, want)
	}
	if strings.Contains(strings.Join(args, " "), "hunter2") {
		t.Fatal("a value reached the arguments")
	}
	env := execEnv(map[string]string{"PGPASSWORD": "hunter2"})
	if !slices.Contains(env, "PGPASSWORD=hunter2") {
		t.Fatal("the value must reach docker's environment")
	}
	if execEnv(nil) != nil {
		t.Fatal("no variables keeps the default environment")
	}
}

func TestExecPreservesExitCode(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\nprintf '503\\n' >&2\nexit 7\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var e Engine
	out, err := e.Exec(t.Context(), "bedrock-app-idle-r1", nil, "/check")
	if err == nil {
		t.Fatal("expected failing exec to return an error")
	}
	if out != "503" {
		t.Fatalf("output %q, want %q", out, "503")
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
		t.Fatalf("error %v does not wrap exit code 7", err)
	}
}
