package restic

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/docker"
)

// TestResticRunsAgainstARealRepository drives the pinned restic image
// through a whole cycle against a repository on local disk: init, backup,
// list, forget and restore. It proves what the fake Docker cannot, that the
// shell entrypoint reads the password and credentials from the mounted file
// as restic needs them, including characters a shell would otherwise act
// on. It needs Docker and pulls the image, so it runs only when asked:
//
//	BEDROCK_DOCKER_TESTS=1 go test ./internal/restic -run RealRepository
func TestResticRunsAgainstARealRepository(t *testing.T) {
	if os.Getenv("BEDROCK_DOCKER_TESTS") == "" {
		t.Skip("set BEDROCK_DOCKER_TESTS=1 to run against Docker")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	host := os.Getenv("DOCKER_HOST")
	if host == "" {
		host = "unix:///var/run/docker.sock"
	}
	if !strings.HasPrefix(host, "unix:///") {
		t.Fatal("the real-repository proof needs a local Docker socket")
	}
	// Pin both clients to this socket, independent of any saved CLI context.
	t.Setenv("DOCKER_HOST", host)
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("TMPDIR", t.TempDir())
	e, err := docker.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	// Docker chooses new anonymous volume names. Register each cleanup as
	// soon as creation succeeds, including when setup of the next one fails.
	createVolume := func() string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "docker", "--host", host, "volume", "create")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("create fixture volume: %v", err)
		}
		name := strings.TrimSpace(string(out))
		if name == "" {
			t.Fatal("Docker did not return a volume name")
		}
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if out, err := exec.CommandContext(cleanup, "docker", "--host", host, "volume", "rm", name).CombinedOutput(); err != nil {
				t.Errorf("remove fixture volume %s: %s: %v", name, out, err)
			}
		})
		return name
	}
	volume := createVolume()
	cache := createVolume()
	owner := "restic-test-" + volume
	// Docker Desktop can give I/O errors when restic backs up a bind mount.
	// Seed the private data volume with the same pinned image as the backup.
	cmd := exec.CommandContext(ctx, "docker", "--host", host, "run", "--rm", "--network", "none",
		"-v", volume+":/v", "--entrypoint", "/bin/sh", Image, "-c", "echo kept > /v/note.txt")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("seed fixture volume: %s: %v", out, err)
	}
	repo, restored := t.TempDir(), t.TempDir()
	password := `it's a "pass" $HOME ` + "`word`" + ` \ ; & | end`
	runner := func(password string) Runner {
		return Runner{Engine: e, Owner: owner, cacheVolume: cache, Repo: Repo{
			Repository: "/repo", Password: password,
			// Unused by a local repository, but carried the same way.
			Env: []string{"AWS_ACCESS_KEY_ID=id", "AWS_SECRET_ACCESS_KEY=s'e\"c r$et"},
		}}
	}
	r := runner(password)
	repoMount := []string{repo + ":/repo"}
	withRepo := func(mounts ...string) []string { return append(append([]string{}, repoMount...), mounts...) }

	// Ensure runs without mounts in helios, against a bucket; a local
	// repository needs its directory, so init runs through run directly.
	if _, err := r.run(ctx, withRepo(), "init", "--json"); err != nil {
		t.Fatalf("init: %v", err)
	}
	lines, err := r.run(ctx, withRepo(), "init", "--json")
	if err == nil {
		t.Fatal("a second init must fail")
	}
	if !contains(lines, "already initialized") && !contains(lines, "already exists") {
		t.Fatalf("a second init must say the repository exists: %v", lines)
	}
	summary, err := r.Backup(ctx, "box", withRepo(VolumeMount(volume, "files", true)), DataRoot)
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	if summary.SnapshotID == "" || summary.TotalFiles != 1 {
		t.Fatalf("summary: %+v", summary)
	}
	snaps, err := r.run(ctx, withRepo(), "snapshots", "--json", "--host", "box", "--tag", Tag)
	if err != nil || !contains(snaps, summary.SnapshotID) {
		t.Fatalf("snapshots: %v %v", err, snaps)
	}
	// Retention against the real thing: the backup above and six more a
	// day apart, three of them release checkpoints, under a policy that
	// keeps three days.
	local := r
	local.localMounts = repoMount
	ids := map[string]string{}
	firstDay := time.Now().UTC().AddDate(0, 0, -7)
	for day, name := range []string{"old", "live-checkpoint", "expired-checkpoint", "plain", "kept-checkpoint", "yesterday"} {
		args := []string{"backup", "--json", "--host", "box", "--tag", Tag, "--time", firstDay.AddDate(0, 0, day).Format("2006-01-02 15:04:05")}
		if strings.HasSuffix(name, "checkpoint") {
			args = append(args, "--tag", ReleaseCheckpointTag)
		}
		lines, err := r.run(ctx, withRepo(VolumeMount(volume, "files", true)), append(args, DataRoot)...)
		if err != nil {
			t.Fatalf("backup %s: %v", name, err)
		}
		for _, l := range lines {
			var s struct {
				Type string `json:"message_type"`
				ID   string `json:"snapshot_id"`
			}
			if json.Unmarshal([]byte(l), &s) == nil && s.Type == "summary" {
				ids[name] = s.ID
			}
		}
		if ids[name] == "" {
			t.Fatalf("backup %s reported no snapshot", name)
		}
	}
	// A second host writes a different payload to the same repository. Its
	// snapshot has no local receipt. Both prune modes must leave it restorable.
	foreignSeed := exec.CommandContext(ctx, "docker", "--host", host, "run", "--rm", "--network", "none",
		"-v", volume+":/v", "--entrypoint", "/bin/sh", Image, "-c", "echo other-host > /v/note.txt")
	if out, err := foreignSeed.CombinedOutput(); err != nil {
		t.Fatalf("seed the other host's data: %s: %v", out, err)
	}
	foreign, err := r.Backup(ctx, "second-box", withRepo(VolumeMount(volume, "files", true)), DataRoot)
	if err != nil || foreign.SnapshotID == "" {
		t.Fatalf("capture the other host's data: %+v, %v", foreign, err)
	}
	before, err := local.AllSnapshots(ctx)
	if err != nil || len(before) != 8 {
		t.Fatalf("snapshots before retention: %d %v", len(before), err)
	}
	// The first backup is on record as a release before 0.7.10 recorded it.
	// It was taken without --time, so its time is the start restic reported.
	captured := Captured{Full: map[string]bool{}, Short: []ShortCapture{{Prefix: summary.SnapshotID[:8], At: summary.BackupStart}}}
	for _, id := range ids {
		captured.Full[id] = true
	}
	forgotten, err := local.Forget(ctx, "box", Keep{Daily: 3}, captured, func(s Snapshot) bool {
		return s.ID == ids["expired-checkpoint"] || s.ID == ids["kept-checkpoint"]
	})
	if err != nil {
		t.Fatalf("forget: %v", err)
	}
	// The three newest days are the first backup, taken now, "yesterday"
	// and "kept-checkpoint": expired, but the policy keeps it as an ordinary
	// snapshot. Of the four the policy drops, the live checkpoint stays.
	if forgotten != (Forgotten{Snapshots: 3, Checkpoints: 1, CheckpointsKept: 1}) {
		t.Fatalf("forgotten: %+v", forgotten)
	}
	after, err := local.AllSnapshots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, s := range after {
		left = append(left, s.ID)
	}
	slices.Sort(left)
	want := []string{foreign.SnapshotID, summary.SnapshotID, ids["yesterday"], ids["kept-checkpoint"], ids["live-checkpoint"]}
	slices.Sort(want)
	if !slices.Equal(left, want) {
		t.Fatalf("snapshots after retention: %v, want %v", left, want)
	}
	// A second application finds only the protected checkpoint to drop.
	if again, err := local.Forget(ctx, "box", Keep{Daily: 3}, captured, nil); err != nil || again != (Forgotten{CheckpointsKept: 1}) {
		t.Fatalf("second forget: %+v %v", again, err)
	}
	if err := local.Prune(ctx, false); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if err := local.Prune(ctx, true); err != nil {
		t.Fatalf("full prune: %v", err)
	}
	if used, err := local.UsedBytes(ctx); err != nil || used <= 0 {
		t.Fatalf("used bytes %d, %v", used, err)
	}
	if err := local.Unlock(ctx); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	// RestoreSize runs without mounts too; this is its command. The bytes
	// are the one file's five; restic's count is every entry a restore
	// writes, so the file and the three directories above it.
	stats, err := r.run(ctx, withRepo(), "stats", summary.SnapshotID, "--mode", "restore-size", "--json")
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if size, err := restoreSize(stats); err != nil || size != (Size{Bytes: int64(len("kept\n")), Files: 4}) {
		t.Fatalf("restore size %+v, %v from %v", size, err, stats)
	}
	if _, err := r.Restore(ctx, summary.SnapshotID, "box", withRepo(DirMount(restored, false))); err != nil {
		t.Fatalf("restore: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(restored, "volumes", "files", "note.txt"))
	if err != nil || string(got) != "kept\n" {
		t.Fatalf("restored %q %v", got, err)
	}
	otherDir := t.TempDir()
	if _, err := r.Restore(ctx, foreign.SnapshotID, "second-box", withRepo(DirMount(otherDir, false))); err != nil {
		t.Fatalf("restore the other host after both prunes: %v", err)
	}
	other, err := os.ReadFile(filepath.Join(otherDir, "volumes", "files", "note.txt"))
	if err != nil || string(other) != "other-host\n" {
		t.Fatalf("other host's restored data: %q, %v", other, err)
	}
	// The password really is what opens it.
	if _, err := runner(password+"x").run(ctx, withRepo(), "snapshots", "--json"); err == nil {
		t.Fatal("a wrong password opened the repository")
	}
	// Nothing is left behind: no container, and no secrets on disk.
	infos, err := e.Owned(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range infos {
		if c.Labels[docker.LabelApp] == owner {
			t.Fatalf("container %s left behind", c.Name)
		}
	}
	leftovers, err := os.ReadDir(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) > 0 {
		t.Fatalf("secrets left on disk: %v", leftovers)
	}
}

func contains(lines []string, s string) bool {
	return strings.Contains(strings.Join(lines, "\n"), s)
}
