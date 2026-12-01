package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/docker"
	"github.com/kylebegeman/helios/internal/docker/dockertest"
	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/state"
)

func TestSelectedJobSecretsStayOutOfRunAndOperationOutput(t *testing.T) {
	ctx := t.Context()
	store, sec := releaseTestStore(t), newSecrets(t)
	m := releaseTestManifest()
	workload := m.Workloads["web"]
	workload.Secrets = []string{"WORK_KEY"}
	m.Workloads["web"] = workload
	m.Data.Postgres = &manifest.Postgres{Version: "16"}
	const work = "fixture-selected\nsecond-fixture-line"
	const extra = "x9"
	const database = "fixture-database-value"
	_, err := sec.SetAll(m.App, map[string]*string{"WORK_KEY": new(work), "EXTRA_KEY": new(extra), DatabaseURLName: new(database)})
	if err != nil {
		t.Fatal(err)
	}
	rev := releaseTestRevision(t, store, m, "active", state.RevisionActive, time.Now())
	_, rev.SecretsVersion, err = sec.LoadCurrent(m.App)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveRevision(ctx, *rev); err != nil {
		t.Fatal(err)
	}
	fake := dockertest.New(t)
	fake.OnCreate = func(c dockertest.Container) {
		fake.Update(c.Name, func(c *dockertest.Container) {
			c.ExitAfter = 1
			c.Logs = "ordinary output\n" + work + "\n" + extra + "\n" + database + "\n"
		})
	}
	reg := kernel.Registry{}
	reg.Add(RunDefinition{Jobs: NewJobs(store, sec)})
	engine := kernel.New(store, reg, "fixture")
	input, _ := json.Marshal(RunInput{App: m.App, Workload: "web", Command: []string{"fixture-job"}, Secrets: []string{"EXTRA_KEY"}})
	var events bytes.Buffer
	receipt, err := engine.Run(ctx, RunKind, input, func(e kernel.Event) { events.WriteString(e.Line) })
	if err != nil || receipt.Status != state.Succeeded {
		t.Fatalf("job failed: %v %+v", err, receipt)
	}
	op, err := engine.OutputOf(ctx, receipt.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	runs, err := store.JobRuns(ctx, m.App, "web", 1)
	if err != nil || len(runs) != 1 {
		t.Fatal("missing job record", err)
	}
	for name, output := range map[string]string{"stream": events.String(), "operation": op.Steps[0].Output, "job": runs[0].Output} {
		if !strings.Contains(output, "ordinary output") {
			t.Errorf("%s lost ordinary diagnostics", name)
		}
		for _, value := range []string{"fixture-selected", "second-fixture-line", extra, database} {
			if strings.Contains(output, value) {
				t.Errorf("%s retained a selected credential", name)
			}
		}
	}
}

type outputFixture struct {
	jobFixture
	tail string
}

func (f *outputFixture) LogTail(context.Context, string, int) string { return f.tail }

func TestJobRecoveryWithUnknownCredentialSetOmitsOutput(t *testing.T) {
	store := releaseTestStore(t)
	ctx := t.Context()
	run := state.JobRun{App: "test", Workload: "work", Revision: "forgotten", Kind: JobRun, StartedAt: time.Now(), Container: "fixture-job"}
	id, err := store.StartJobRun(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	e := &outputFixture{jobFixture: jobFixture{containers: []docker.Info{{Name: run.Container, Labels: imageLabels(run.App, run.Workload, run.Revision)}}}, tail: "fixture-private-output"}
	wg, err := reconcileJobRuns(ctx, store, e, mustOpen(t, store), time.Now(), func(string, ...any) {})
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.JobRun(ctx, id)
	if err != nil || record.FinishedAt.IsZero() || strings.Contains(record.Output, e.tail) {
		t.Fatal("an adopted job needs a closed, credential-safe record")
	}
}

func TestCredentialFilterAcrossDockerFrames(t *testing.T) {
	var out bytes.Buffer
	w := jobSecrets{"fixture", "fixture-long"}.writer(&out)
	for _, chunk := range []string{"prompt> ", "fi", "xture-", "long", " or fi", "xture", "!"} {
		if _, err := w.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
		if chunk == "prompt> " && out.String() != "prompt> " {
			t.Fatal("interactive prompt was buffered")
		}
	}
	if err := w.flush(); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "prompt> [redacted] or [redacted]!" {
		t.Errorf("incomplete or overlapping match: %q", got)
	}
}

func TestRecoveredJobTailUsesThePinnedBundleIncludingOneOffSecrets(t *testing.T) {
	store, sec := releaseTestStore(t), newSecrets(t)
	m := releaseTestManifest()
	rev := releaseTestRevision(t, store, m, "earlier", state.RevisionRetired, time.Now())
	const value = "fixture-extra-before-rotation"
	var err error
	rev.SecretsVersion, err = sec.Set(m.App, "EXTRA", value)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveRevision(t.Context(), *rev); err != nil {
		t.Fatal(err)
	}
	if _, err := sec.Set(m.App, "EXTRA", "fixture-rotated"); err != nil {
		t.Fatal(err)
	}
	e := &outputFixture{tail: "public diagnostic\n" + value}
	run := state.JobRun{App: m.App, Revision: rev.ID}
	got := recoveredJobOutput(t.Context(), store, sec, e, run, "immutable-id")
	if !strings.Contains(got, "public diagnostic") || strings.Contains(got, value) {
		t.Fatal("recovery used the wrong bundle")
	}
	if err := os.Remove(sec.KeyPath); err != nil {
		t.Fatal(err)
	}
	got = recoveredJobOutput(t.Context(), store, sec, e, run, "immutable-id")
	if strings.Contains(got, "public diagnostic") || strings.Contains(got, value) {
		t.Fatal("unreadable pinned secrets must omit the entire tail")
	}
}
