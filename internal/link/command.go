package link

import (
	"io"
	"net"
	"os"
	"os/exec"
	"sync"
	"time"
)

// cmdConn makes a subprocess's stdio look like a network connection.
type cmdConn struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *os.File
	one sync.Once
}

func dialCommand(argv []string) (net.Conn, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// An os.Pipe, unlike StdoutPipe, supports read deadlines.
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout = w
	err = cmd.Start()
	w.Close()
	if err != nil {
		r.Close()
		return nil, err
	}
	return &cmdConn{cmd: cmd, in: in, out: r}, nil
}

func (c *cmdConn) Read(p []byte) (int, error)  { return c.out.Read(p) }
func (c *cmdConn) Write(p []byte) (int, error) { return c.in.Write(p) }
func (c *cmdConn) Close() error {
	c.one.Do(func() {
		c.in.Close()
		c.cmd.Process.Kill()
		c.out.Close()
		go c.cmd.Wait()
	})
	return nil
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

func (c *cmdConn) LocalAddr() net.Addr                { return pipeAddr{} }
func (c *cmdConn) RemoteAddr() net.Addr               { return pipeAddr{} }
func (c *cmdConn) SetDeadline(t time.Time) error      { return c.SetReadDeadline(t) }
func (c *cmdConn) SetReadDeadline(t time.Time) error  { c.out.SetReadDeadline(t); return nil }
func (c *cmdConn) SetWriteDeadline(t time.Time) error { return nil }
