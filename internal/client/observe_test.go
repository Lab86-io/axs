package client

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/Lab86-io/access/internal/server"
	"github.com/Lab86-io/access/internal/wire"
)

func TestCrossMachineRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	t.Parallel()
	owner, reader, other := newID(t), newID(t), newID(t)
	caps := wire.Caps{Ops: []string{"job.observe"}}
	keys := []server.AuthEntry{{Key: owner.Pub, Caps: wire.Caps{Ops: []string{"exec"}}}, {Key: reader.Pub, Caps: caps}, {Key: other.Pub, Caps: caps}}
	h := startHost(t, keys...)
	c, r, o := h.client(owner, ""), h.client(reader, ""), h.client(other, "")
	release := filepath.Join(t.TempDir(), "release")
	j := mustExec(t, c, wire.ExecParams{
		Argv:      []string{"sh", "-c", `echo live; while [ ! -f "$1" ]; do sleep 0.1; done; echo done >&2; exit 7`, "sh", release},
		TimeoutMs: 20000, View: wire.View{WaitMs: 1},
	})
	otherJob := mustExec(t, c, wire.ExecParams{Argv: []string{"echo", "other"}})
	ctx := ctxT(t)
	observe := func(c *Client, id string) (wire.JobResult, error) {
		var result wire.JobResult
		err := c.Call(ctx, "job.observe", wire.ObserveParams{Job: id}, 0, nil, &result, nil)
		return result, err
	}
	denied := func(c *Client, id string) {
		t.Helper()
		_, err := observe(c, id)
		wantCode(t, err, "no_such_job")
	}
	denied(r, j.Job)
	change := func(c *Client, op, key string, ttl int64) error {
		t.Helper()
		var out wire.ShareResult
		err := c.Call(ctx, "job."+op, wire.ShareParams{Job: j.Job, Reader: key, TTLms: ttl}, 0, nil, &out, nil)
		if err == nil && (out.Job != j.Job || (out.ExpiresAt > 0) != (op == "share")) {
			t.Fatalf("share result: %+v", out)
		}
		return err
	}
	for _, ttl := range []int64{-1, 0, 999, 86400001, 1 << 60} {
		wantCode(t, change(c, "share", reader.Pub, ttl), "bad_request")
	}
	wantCode(t, change(c, "share", "invalid", 3000), "bad_request")
	shareID := NewID()
	share := wire.ShareParams{Job: j.Job, Reader: reader.Pub, TTLms: 60000}
	var first wire.ShareResult
	if err := c.CallID(ctx, shareID, "job.share", share, 0, nil, &first, nil); err != nil {
		t.Fatal(err)
	}
	c.Close()
	if x, err := observe(r, j.Job); err != nil || x.State != wire.Running || x.Job != j.Job || len(x.Argv) != 0 {
		t.Fatalf("live: %+v %v", x, err)
	}
	denied(r, otherJob.Job)
	denied(o, j.Job)
	_, err := r.Exec(ctx, NewID(), wire.ExecParams{Argv: []string{"echo", "blocked"}}, nil)
	wantCode(t, err, "forbidden")
	for _, op := range []string{"job.wait", "job.list", "job.signal", "job.input", "job.attach", "job.read", "job.share", "job.unshare"} {
		wantCode(t, r.Call(ctx, op, wire.JobParams{Job: j.Job}, 0, nil, nil, nil), "forbidden")
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for {
		x, err := observe(r, j.Job)
		if err != nil {
			t.Fatal(err)
		}
		if x.State != wire.Running {
			if x.ExitCode == nil || *x.ExitCode != 7 || x.Stdout.Data != "live\n" || x.Stderr.Data != "done\n" {
				t.Fatalf("result: %+v", x)
			}
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	c = h.client(owner, "")
	if err := change(c, "unshare", reader.Pub, 0); err != nil {
		t.Fatal(err)
	}
	denied(r, j.Job)
	// Redelivery following an uncertain reply must not restore a revoked share.
	var again wire.ShareResult
	if err := c.CallID(ctx, shareID, "job.share", share, 0, nil, &again, nil); err != nil || again != first {
		t.Fatalf("repeated receipt: %+v %v", again, err)
	}
	denied(r, j.Job)
	if err := change(c, "share", reader.Pub, 60000); err != nil {
		t.Fatal(err)
	}
	if err := change(c, "share", other.Pub, 1000); err != nil {
		t.Fatal(err)
	}
	denied(r, j.Job)
	if err := change(c, "unshare", reader.Pub, 0); err != nil {
		t.Fatal(err)
	}
	if _, err = observe(o, j.Job); err != nil {
		t.Fatal(err)
	}
	h.authorize(keys[:2]...)
	_, err = observe(o, j.Job)
	wantCode(t, err, "unauthorized")
	h.authorize(keys...)
	time.Sleep(1050 * time.Millisecond)
	denied(o, j.Job)
}
