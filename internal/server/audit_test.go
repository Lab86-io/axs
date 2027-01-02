package server

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Lab86-io/access/internal/wire"
)

func TestAuditMetadata(t *testing.T) {
	for _, metadata := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "audit.jsonl")
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		s := Server{audit: f, AuditMetadata: metadata}
		const id = "audit-0000000001"
		for _, tc := range []struct{ op, params string }{
			{"exec", `{"argv":["sensitive-arg"],"env":{"K":"never-log"},"stdin_tag":"never-log"}`},
			{"exec", `{"script":"sensitive-script"}`},
			{"job.live", `{"start_id":"audit-0000000001","start":{"argv":["sensitive-nested"]}}`},
			{"fs.read", `{"path":"sensitive-path","snapshot":"never-log"}`},
			{"tcp", `{"addr":"sensitive-address"}`},
		} {
			s.record("peer", &authz{name: "client"}, &wire.Request{Op: tc.op, ID: id, Params: json.RawMessage(tc.params)}, wire.Refuse("forbidden", "never-log"))
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
		if len(lines) != 5 {
			t.Fatalf("expected five audit lines, got %d", len(lines))
		}
		for _, line := range lines {
			var entry map[string]any
			if err := json.Unmarshal(line, &entry); err != nil {
				t.Fatal(err)
			}
			if entry["name"] != "client" || entry["peer"] != "peer" || entry["error"] != "forbidden" || entry["id"] != id || entry["ts"] == nil {
				t.Errorf("missing metadata: %s", line)
			}
			if (entry["op"] == "exec" || entry["op"] == "job.live") && entry["job"] != wire.JobID("peer", id) {
				t.Errorf("missing job: %s", line)
			}
			if bytes.Contains(line, []byte("never-log")) || bytes.Contains(line, []byte("sensitive-")) == metadata {
				t.Errorf("unexpected audit fields: %s", line)
			}
		}
	}
}

func TestStdinTagFormat(t *testing.T) {
	for _, p := range []wire.ExecParams{
		{Stdin: true, StdinTag: "short"},
		{Stdin: true, StdinTag: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdeg"},
		{StdinTag: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
	} {
		p.Argv = []string{"unused"}
		if e := new(Server).prepare(&authz{}, &p); e == nil || e.Code != "bad_request" || e.Executed != wire.ExecNo {
			t.Errorf("%+v: %v", p, e)
		}
	}
}
