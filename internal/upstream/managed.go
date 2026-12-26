package upstream

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/fanboykun/turso-sync-gateway/internal/config"
)

const (
	startTimeout = 15 * time.Second
	stopTimeout  = 10 * time.Second
	minBackoff   = 500 * time.Millisecond
	maxBackoff   = 30 * time.Second
	stableAfter  = time.Minute // a run this long resets the backoff

	// tursodb never closes a database, so one that a restore replaced still
	// counts towards its limit until it is restarted.
	spareDatabases = 64
)

type managed struct {
	binary string
	args   []string
	env    []string
	base   *atomic.Pointer[url.URL]
	log    *slog.Logger
}

func newManaged(c config.Upstream, hiddenEnv string, base *atomic.Pointer[url.URL], log *slog.Logger) (*managed, error) {
	binary, err := FindBinary(c.Managed.Binary)
	if err != nil {
		return nil, fmt.Errorf("upstream %s: %w", c.Name, err)
	}
	if err := os.MkdirAll(c.DataDir, 0o700); err != nil {
		return nil, fmt.Errorf("upstream %s: %w", c.Name, err)
	}
	m := &managed{
		binary: binary,
		args:   []string{"--sync-dir", c.DataDir, "--sync-max-databases", strconv.Itoa(c.MaxDatabases + spareDatabases)},
		base:   base,
		log:    log,
	}
	if c.Managed.Workers > 0 {
		m.args = append(m.args, "--sync-workers", strconv.Itoa(c.Managed.Workers))
	}
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); hiddenEnv == "" || name != hiddenEnv {
			m.env = append(m.env, kv)
		}
	}
	return m, nil
}

// FindBinary looks for tursodb where configured, else next to the gateway, else
// in PATH.
func FindBinary(configured string) (string, error) {
	if configured != "" {
		return exec.LookPath(configured)
	}
	name := "tursodb"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if self, err := os.Executable(); err == nil {
		if path, err := exec.LookPath(filepath.Join(filepath.Dir(self), name)); err == nil {
			return path, nil
		}
	}
	path, err := exec.LookPath(name)
	if err != nil {
		return "", errors.New("tursodb not found next to the gateway or in PATH; install it or set managed.binary")
	}
	return path, nil
}

// run keeps tursodb running until ctx is done.
func (m *managed) run(ctx context.Context) {
	// On Linux the child is killed when the thread that started it ends, so
	// that a crashed gateway leaves no orphan holding the databases. Keep that
	// thread alive for as long as this function runs.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	backoff := minBackoff
	for ctx.Err() == nil {
		started := time.Now()
		err := m.runOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) >= stableAfter {
			backoff = minBackoff
		}
		m.log.Error("tursodb stopped, restarting", "error", err, "in", backoff)
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func (m *managed) runOnce(ctx context.Context) error {
	addr, err := freeAddress()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, m.binary, append([]string{"--sync-server", addr}, m.args...)...)
	cmd.Env = m.env
	cmd.SysProcAttr = sysProcAttr()
	cmd.WaitDelay = stopTimeout
	cmd.Cancel = func() error {
		// Let requests in progress finish. Windows cannot send an interrupt.
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	output, writer := io.Pipe()
	cmd.Stdout, cmd.Stderr = writer, writer
	defer writer.Close()
	var running atomic.Bool
	go m.logOutput(output, &running)

	if err := cmd.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	if err := waitListening(addr, exited); err != nil {
		cmd.Process.Kill()
		return err
	}
	running.Store(true)
	m.log.Info("tursodb is running", "pid", cmd.Process.Pid, "address", addr)
	m.base.Store(&url.URL{Scheme: "http", Host: addr})
	defer m.base.Store(nil)

	err = <-exited
	if err == nil {
		err = errors.New("exited without an error")
	}
	return err
}

func (m *managed) logOutput(r io.Reader, running *atomic.Bool) {
	lines := bufio.NewScanner(r)
	for lines.Scan() {
		// Once it is running, tursodb's messages can quote client SQL, so keep
		// them out of the normal log, except for a panic.
		level := slog.LevelDebug
		if !running.Load() || strings.Contains(lines.Text(), "panicked") {
			level = slog.LevelWarn
		}
		m.log.Log(context.Background(), level, "tursodb: "+lines.Text())
	}
	// Reached early only by an overlong line. Keep reading, or tursodb blocks.
	io.Copy(io.Discard, r)
}

// freeAddress picks a loopback port. Another process could take it before
// tursodb does; tursodb then exits and run tries again with a new one.
func freeAddress() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer l.Close()
	return l.Addr().String(), nil
}

func waitListening(addr string, exited chan error) error {
	deadline := time.After(startTimeout)
	for {
		select {
		case err := <-exited:
			return fmt.Errorf("exited during startup: %w", err)
		case <-deadline:
			return errors.New("did not start listening in time")
		case <-time.After(50 * time.Millisecond):
		}
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			continue
		}
		conn.Close()
		return nil
	}
}
