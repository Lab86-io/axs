package server

import (
	"testing"

	"github.com/Lab86-io/axs/internal/ident"
)

// A reset that one port writes must mean nothing on the other.
func TestPortsHaveTheirOwnResets(t *testing.T) {
	id, err := ident.LoadOrCreate(t.TempDir() + "/host_key")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{id: id}
	if *s.resetKey("") == *s.relayHost(ident.Address{}).Reset {
		t.Error("both ports share a key")
	}
}
