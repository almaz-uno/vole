package audiocpp

import (
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// managedServer owns an audiocpp_server child process launched by vole.
type managedServer struct {
	cmd      *exec.Cmd
	unixSock string // non-empty when managed over a unix socket (removed on stop)
	done     chan struct{}

	mu      sync.Mutex
	exitErr error
}

// FindServerBin locates the audiocpp_server executable. When configured is
// non-empty it is verified to exist and be executable; otherwise vole checks:
//  1. next to the running vole binary (release tarball layout),
//  2. ~/.local/bin/audiocpp_server,
//  3. PATH (exec.LookPath).
//
// Returns "" if no executable binary is found.
func FindServerBin(configured string) string {
	if configured != "" {
		if isExecutableFile(configured) {
			return configured
		}
		return ""
	}
	if exe, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
		cand := filepath.Join(filepath.Dir(exe), "audiocpp_server")
		if isExecutableFile(cand) {
			return cand
		}
	}
	if home := os.Getenv("HOME"); home != "" {
		cand := filepath.Join(home, ".local", "bin", "audiocpp_server")
		if isExecutableFile(cand) {
			return cand
		}
	}
	if p, err := exec.LookPath("audiocpp_server"); err == nil {
		return p
	}
	return ""
}

func isExecutableFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0
}

func defaultManagedSocket() string {
	if rt := os.Getenv("XDG_RUNTIME_DIR"); rt != "" {
		return filepath.Join(rt, "vole-audiocpp.sock")
	}
	return fmt.Sprintf("/tmp/vole-audiocpp-%d.sock", os.Getuid())
}

func startManagedServer(cfg Config, unixSock, baseURL string) (*managedServer, error) {
	if cfg.ModelPath == "" {
		return nil, fmt.Errorf("audiocpp: model_path is required when server_bin is set")
	}

	args := []string{"--no-ui"}
	if unixSock != "" {
		_ = os.Remove(unixSock) // clean up stale socket
		args = append(args, "--host", "unix:"+unixSock)
	} else {
		u, err := url.Parse(baseURL)
		if err != nil {
			return nil, fmt.Errorf("audiocpp: parse url %q: %w", baseURL, err)
		}
		if host := u.Hostname(); host != "" {
			args = append(args, "--host", host)
		}
		if port := u.Port(); port != "" {
			args = append(args, "--port", port)
		}
	}

	args = append(args,
		"--model", cfg.ModelPath,
		"--family", "gigaam_asr",
		"--task", "asr",
		"--mode", "streaming",
		"--model-id", cfg.Model,
		"--session-option", fmt.Sprintf("gigaam_asr.future_context_ms=%d", cfg.FutureContextMs),
		"--session-option", "gigaam_asr.head="+cfg.Head,
		"--backend", cfg.Backend,
		"--threads", strconv.Itoa(cfg.Threads),
	)

	cmd := exec.Command(cfg.ServerBin, args...)
	cmd.Stdout = os.Stderr // keep daemon stdout clean; route logs to stderr/journald
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("audiocpp: start %s: %w", cfg.ServerBin, err)
	}

	ms := &managedServer{
		cmd:      cmd,
		unixSock: unixSock,
		done:     make(chan struct{}),
	}
	go func() {
		err := cmd.Wait()
		if err != nil {
			fmt.Fprintf(os.Stderr, "[vole] audiocpp_server exited: %v\n", err)
		}
		ms.mu.Lock()
		ms.exitErr = err
		ms.mu.Unlock()
		close(ms.done)
	}()
	return ms, nil
}

func (m *managedServer) err() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.exitErr != nil {
		return fmt.Errorf("audiocpp_server exited: %w", m.exitErr)
	}
	return fmt.Errorf("audiocpp_server exited unexpectedly")
}

func (m *managedServer) stop() {
	if m == nil || m.cmd == nil || m.cmd.Process == nil {
		return
	}
	_ = m.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-m.done:
	case <-time.After(3 * time.Second):
		_ = m.cmd.Process.Kill()
		<-m.done
	}
	if m.unixSock != "" {
		_ = os.Remove(m.unixSock)
	}
}
