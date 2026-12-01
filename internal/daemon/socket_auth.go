package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/kylebegeman/helios/internal/api"
	"github.com/kylebegeman/helios/internal/app"
	"github.com/kylebegeman/helios/internal/gitdeploy"
	"github.com/kylebegeman/helios/internal/manifest"
)

type socketRole uint8
type socketRoleKey struct{}

const (
	socketOperator socketRole = iota + 1
	socketGit
)

func socketCaller(ctx context.Context, conn net.Conn) context.Context {
	c, ok := conn.(*net.UnixConn)
	if !ok {
		return ctx
	}
	raw, err := c.SyscallConn()
	if err != nil {
		return ctx
	}
	var uid uint32
	var credErr error
	if err := raw.Control(func(fd uintptr) { uid, credErr = socketPeerUID(int(fd)) }); err != nil || credErr != nil {
		return ctx
	}
	if uid == 0 || int(uid) == os.Geteuid() {
		return context.WithValue(ctx, socketRoleKey{}, socketOperator)
	}
	if u, err := user.Lookup(gitdeploy.User); err == nil && u.Uid == strconv.FormatUint(uint64(uid), 10) {
		return context.WithValue(ctx, socketRoleKey{}, socketGit)
	}
	return ctx
}

func authorizeSocket(r *http.Request, op *api.RunRequest) bool {
	role, _ := r.Context().Value(socketRoleKey{}).(socketRole)
	switch role {
	case socketOperator:
		return true
	case socketGit:
		if op == nil {
			return r.Method == http.MethodGet && r.URL.Path == "/v1/version"
		}
		return op.Kind == app.DeployKind && allowedPushSource(op.Input, gitdeploy.BuildsDir)
	default:
		return false
	}
}

// The local Git service submits the source it exported for an app. Only
// the fields set by gitdeploy.Deploy belong in that service's request.
func allowedPushSource(input json.RawMessage, root string) bool {
	var push struct {
		Source   string
		Revision string
		Commit   string
		Signer   string
		Restore  struct{} // older clients serialize an empty restore object
	}
	dec := json.NewDecoder(bytes.NewReader(input))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&push); err != nil || !filepath.IsAbs(push.Source) || filepath.Clean(push.Source) != push.Source {
		return false
	}
	rel, err := filepath.Rel(root, push.Source)
	if err != nil {
		return false
	}
	name, tree, ok := strings.Cut(rel, string(filepath.Separator))
	if !ok || !gitdeploy.ValidApp(name) || filepath.Base(tree) != tree || tree == "" {
		return false
	}
	// Check the exported directory and each ancestor against the fixed
	// Git build root. On macOS a parent of the root itself can be a link.
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	resolved, err := filepath.EvalSymlinks(push.Source)
	if err != nil || resolved != filepath.Join(resolvedRoot, rel) {
		return false
	}
	m, err := manifest.Load(resolved)
	return err == nil && m.App == name
}
