package nst

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type ExternalNatsServer struct {
	t       testing.TB
	Process *exec.Cmd
	Connections
	// logs tracks the goroutines forwarding process output to t
	logs sync.WaitGroup
	// done is closed once output is drained and the process is reaped
	done chan struct{}
	once sync.Once
}

// shutdownTimeout max time Shutdown waits for the process to exit
const shutdownTimeout = 10 * time.Second

type Ports struct {
	Nats       []string `json:"nats,omitempty"`
	Cluster    []string `json:"cluster,omitempty"`
	Monitoring []string `json:"monitoring,omitempty"`
	WebSocket  []string `json:"websocket,omitempty"`
}

func StartExternalProcessWithConfig(t testing.TB, fp string) *ExternalNatsServer {
	if fp == "" {
		dir, err := os.MkdirTemp(os.TempDir(), "nats-server-*.conf")
		require.NoError(t, err)
		fp = filepath.Join(dir, "server.conf")
		require.NoError(t, os.WriteFile(fp, Conf{}.Marshal(t), 0o644))
		require.NoError(t, err)
	}
	portsFileDir := filepath.Dir(fp)

	var conf *ResolverConf
	var process *exec.Cmd
	conf = ParseConf(t, fp)
	wantsLog := conf.Debug || conf.Trace

	if conf.PortsFileDir == "" {
		conf.PortsFileDir = portsFileDir
		require.NoError(t, os.WriteFile(fp, conf.Marshal(t), 0o644))
	} else {
		portsFileDir = conf.PortsFileDir
	}
	var stdout, stderr io.ReadCloser
	process = exec.Command("nats-server", "-c", fp)
	if wantsLog {
		var err error
		stdout, err = process.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		stderr, err = process.StderrPipe()
		if err != nil {
			t.Fatal(err)
		}
	}

	if err := process.Start(); err != nil {
		t.Fatal(err)
	}

	es := &ExternalNatsServer{
		t:           t,
		Process:     process,
		Connections: Connections{t: t},
		done:        make(chan struct{}),
	}

	if wantsLog {
		for _, r := range []io.Reader{stdout, stderr} {
			es.logs.Add(1)
			go func(r io.Reader) {
				defer es.logs.Done()
				scanner := bufio.NewScanner(r)
				for scanner.Scan() {
					t.Logf("%s\n", scanner.Text())
				}
				// line too long for the scanner - drain so the
				// process doesn't block on a full pipe
				_, _ = io.Copy(io.Discard, r)
			}(r)
		}
	}

	go func() {
		// pipes hit eof when the process exits - wait must not be
		// called before all reads from the pipes complete
		es.logs.Wait()
		_ = process.Wait()
		close(es.done)
	}()

	// safety net for callers that forget to shutdown, also makes sure
	// nothing logs to t after the test completes
	t.Cleanup(es.Shutdown)

	portsFile := filepath.Join(portsFileDir, fmt.Sprintf("nats-server_%d.ports", process.Process.Pid))
	start := time.Now()
	var ports *Ports
	for i := 0; ; i++ {
		if time.Since(start) > 10*time.Second {
			break
		}
		if _, err := os.Stat(portsFile); err == nil {
			d, err := os.ReadFile(portsFile)
			if err == nil {
				var p Ports
				if err := json.Unmarshal(d, &p); err == nil {
					ports = &p
					break
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}

	if ports == nil {
		t.Fatal("nats-server not started")
		return nil
	}

	es.ConnectionPorts = ConnectionPorts{
		Nats:       ports.Nats,
		WebSocket:  ports.WebSocket,
		Cluster:    ports.Cluster,
		Monitoring: ports.Monitoring,
	}
	return es
}

// Shutdown closes tracked connections, kills the process and waits for it
// to exit and for its output to be drained. After it returns nothing logs
// to t. It is safe to call multiple times.
func (es *ExternalNatsServer) Shutdown() {
	es.once.Do(func() {
		es.Connections.Shutdown()
		_ = es.Process.Process.Kill()
		select {
		case <-es.done:
		case <-time.After(shutdownTimeout):
			es.t.Logf("nats-server (pid %d) didn't exit after %v", es.Process.Process.Pid, shutdownTimeout)
		}
	})
}
