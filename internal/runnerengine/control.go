package runnerengine

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/platform/datalock"
)

type runnerControlEndpoint struct {
	Address  string `json:"address"`
	Token    string `json:"token"`
	DataDir  string `json:"dataDir"`
	Instance string `json:"instance"`
}

type runnerExit struct {
	Instance string    `json:"instance"`
	Status   string    `json:"status"`
	Time     time.Time `json:"time"`
}

type runnerControl struct {
	endpoint runnerControlEndpoint
	dir      string
	server   *http.Server
	done     chan struct{}
	result   runnerExit
}

func canonicalRunnerDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

func startRunnerControl(dir string, cancel context.CancelFunc) (*runnerControl, error) {
	canonical, err := canonicalRunnerDir(dir)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(filepath.Join(dir, "runner"), 0700); err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, errors.New("runner control listen failed")
	}
	var secret [48]byte
	if _, err = rand.Read(secret[:]); err != nil {
		listener.Close()
		return nil, errors.New("runner control random generation failed")
	}
	c := &runnerControl{dir: dir, done: make(chan struct{}), endpoint: runnerControlEndpoint{Address: listener.Addr().String(), Token: hex.EncodeToString(secret[:32]), Instance: hex.EncodeToString(secret[32:]), DataDir: canonical}}
	c.server = &http.Server{ReadHeaderTimeout: 3 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, splitErr := net.SplitHostPort(r.RemoteAddr)
		if splitErr != nil || host != "127.0.0.1" || r.Host != c.endpoint.Address || r.Header.Get("Origin") != "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+c.endpoint.Token)) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/stop" {
			http.Error(w, "method or path rejected", http.StatusMethodNotAllowed)
			return
		}
		cancel()
		select {
		case <-c.done:
			if c.result.Status != "stopped" {
				http.Error(w, "shutdown unconfirmed; inspect runner/exit.json", http.StatusConflict)
				return
			}
			_ = json.NewEncoder(w).Encode(c.result)
		case <-r.Context().Done():
		}
	})}
	// Fence historical exit receipts before publishing the new endpoint.
	running, _ := json.Marshal(runnerExit{Instance: c.endpoint.Instance, Status: "running", Time: time.Now().UTC()})
	if err = atomicfile.Write(filepath.Join(dir, "runner", "exit.json"), running); err != nil {
		listener.Close()
		return nil, err
	}
	raw, _ := json.Marshal(c.endpoint)
	if err = atomicfile.Write(filepath.Join(dir, "runner", "control.json"), raw); err != nil {
		listener.Close()
		return nil, err
	}
	go func() { _ = c.server.Serve(listener) }()
	return c, nil
}

// finish publishes confirmation only after the runner's lifecycle has completed.
func (c *runnerControl) finish(runErr error) error {
	status := "stopped"
	if runErr != nil {
		status = "unconfirmed"
	}
	c.result = runnerExit{Instance: c.endpoint.Instance, Status: status, Time: time.Now().UTC()}
	raw, _ := json.Marshal(c.result)
	err := atomicfile.Write(filepath.Join(c.dir, "runner", "exit.json"), raw)
	if err != nil {
		c.result.Status = "unconfirmed"
	}
	close(c.done)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if shutdownErr := c.server.Shutdown(ctx); shutdownErr != nil {
		_ = c.server.Close()
		err = errors.Join(err, shutdownErr)
	}
	// The data lock still belongs to this runner; no successor can replace this file.
	var removeErr error
	for attempt := 0; attempt < 20; attempt++ {
		removeErr = os.Remove(filepath.Join(c.dir, "runner", "control.json"))
		if removeErr == nil || errors.Is(removeErr, os.ErrNotExist) {
			removeErr = nil
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return errors.Join(err, removeErr)
}

func StopRunner(ctx context.Context, dataDir string, out io.Writer) error {
	dir, err := canonicalRunnerDir(dataDir)
	if err != nil {
		return errors.New("runner data directory is unavailable")
	}
	if out == nil {
		out = os.Stdout
	}
	raw, err := os.ReadFile(filepath.Join(dir, "runner", "control.json"))
	if errors.Is(err, os.ErrNotExist) {
		// Absence alone is not a stop proof: an active local/Hub or older runner may own it.
		lock, lockErr := datalock.Acquire(dir)
		if lockErr != nil {
			return errors.New("data directory occupied; runner control unavailable")
		}
		defer func() { _ = lock.Unlock(); _ = lock.Close() }()
		exitRaw, readErr := os.ReadFile(filepath.Join(dir, "runner", "exit.json"))
		var last runnerExit
		if readErr != nil || json.Unmarshal(exitRaw, &last) != nil || last.Instance == "" || last.Status != "stopped" {
			return errors.New("runner stop state is unknown; no confirmed exit record")
		}
		_, err = fmt.Fprintln(out, "already-stopped")
		return err
	}
	if err != nil {
		return errors.New("runner control record unavailable")
	}
	var ep runnerControlEndpoint
	if json.Unmarshal(raw, &ep) != nil {
		return errors.New("invalid runner control record")
	}
	host, port, err := net.SplitHostPort(ep.Address)
	if err != nil || host != "127.0.0.1" || port == "" || ep.DataDir != dir || len(ep.Token) != 64 || len(ep.Instance) != 32 {
		return errors.New("runner control identity mismatch")
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+ep.Address+"/stop", nil)
	req.Header.Set("Authorization", "Bearer "+ep.Token)
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	res, err := client.Do(req)
	if err != nil {
		// A completed endpoint may remain after an interrupted unlink. Only the
		// matching durable exit plus an unoccupied directory proves that instance.
		lock, lockErr := datalock.Acquire(dir)
		if lockErr == nil {
			defer func() { _ = lock.Unlock(); _ = lock.Close() }()
			exitRaw, readErr := os.ReadFile(filepath.Join(dir, "runner", "exit.json"))
			var last runnerExit
			if readErr == nil && json.Unmarshal(exitRaw, &last) == nil && last.Instance == ep.Instance && last.Status == "stopped" {
				_, err = fmt.Fprintln(out, "already-stopped")
				return err
			}
		}
		return errors.New("runner control unreachable; stop remains unconfirmed")
	}
	defer res.Body.Close()
	var result runnerExit
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&result) != nil || result.Instance != ep.Instance || result.Status != "stopped" {
		return errors.New("runner stop unconfirmed; inspect runner/exit.json")
	}
	// HTTP confirmation proves cleanup; the lock proves the directory was relinquished.
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		lock, lockErr := datalock.Acquire(dir)
		if lockErr == nil {
			_ = lock.Unlock()
			_ = lock.Close()
			_, err = fmt.Fprintln(out, "stopped")
			return err
		}
		// A successor can acquire the lock before this client. Its fresh endpoint
		// fences this request; never send the old request to the new instance.
		nextRaw, readErr := os.ReadFile(filepath.Join(dir, "runner", "control.json"))
		var next runnerControlEndpoint
		if readErr == nil && json.Unmarshal(nextRaw, &next) == nil && next.DataDir == dir && next.Instance != ep.Instance {
			_, err = fmt.Fprintln(out, "stopped")
			return err
		}
		select {
		case <-ctx.Done():
			return errors.New("runner cleanup confirmed but data directory release pending")
		case <-ticker.C:
		}
	}
}
