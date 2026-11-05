package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/platform/datalock"
)

func TestRunnerStopControlAuthenticatedAndWaitsForCompletion(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	control, err := startRunnerControl(dir, cancel)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "runner", "control.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ep runnerControlEndpoint
	if err = json.Unmarshal(raw, &ep); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("POST", "http://"+ep.Address+"/stop", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("unauthenticated status %d", res.StatusCode)
	}
	select {
	case <-ctx.Done():
		t.Fatal("unauthenticated cancellation")
	default:
	}
	for _, attack := range []string{"get", "origin", "host", "token"} {
		req, _ := http.NewRequest("POST", "http://"+ep.Address+"/stop", nil)
		req.Header.Set("Authorization", "Bearer "+ep.Token)
		switch attack {
		case "get":
			req.Method = "GET"
		case "origin":
			req.Header.Set("Origin", "https://example.invalid")
		case "host":
			req.Host = "example.invalid"
		case "token":
			req.Header.Set("Authorization", "Bearer wrong")
		}
		res, requestErr := http.DefaultClient.Do(req)
		if requestErr != nil {
			t.Fatal(requestErr)
		}
		res.Body.Close()
		if res.StatusCode < 400 {
			t.Fatal("invalid control request accepted")
		}
		select {
		case <-ctx.Done():
			t.Fatal("invalid request canceled runner")
		default:
		}
	}
	lock, err := datalock.Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- stopRunner(context.Background(), Config{DataDir: dir, Output: &out}) }()
	select {
	case <-ctx.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("stop did not cancel runner")
	}
	select {
	case <-done:
		t.Fatal("stop returned before cleanup")
	default:
	}
	finished := make(chan struct{})
	go func() {
		if finishErr := control.finish(nil); finishErr != nil {
			t.Errorf("finish: %v", finishErr)
		}
		_ = lock.Unlock()
		_ = lock.Close()
		close(finished)
	}()
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), ep.Token) || !strings.Contains(out.String(), "stopped") {
		t.Fatalf("unexpected public result")
	}
	<-finished
	out.Reset()
	if err = stopRunner(context.Background(), Config{DataDir: dir, Output: &out}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "already-stopped") {
		t.Fatal(out.String())
	}
}

func TestRunnerStopRejectsForeignOrPublicEndpoint(t *testing.T) {
	for _, address := range []string{"192.0.2.1:80", "localhost:80", "127.0.0.1:80"} {
		t.Run(address, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "runner"), 0700); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(runnerControlEndpoint{Address: address, Token: "secret", DataDir: "other", Instance: "old"})
			if err := os.WriteFile(filepath.Join(dir, "runner", "control.json"), raw, 0600); err != nil {
				t.Fatal(err)
			}
			err := stopRunner(context.Background(), Config{DataDir: dir})
			if err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("invalid endpoint accepted or secret leaked: %v", err)
			}
		})
	}
}

func TestRunnerStopStaleEndpointRequiresMatchingExit(t *testing.T) {
	dir := t.TempDir()
	c, err := startRunnerControl(dir, func() {})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(c.endpoint)
	if err = c.finish(nil); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "runner", "control.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err = stopRunner(context.Background(), Config{DataDir: dir, Output: &out}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "already-stopped") {
		t.Fatal(out.String())
	}
	last, _ := json.Marshal(runnerExit{Instance: "other-instance", Status: "stopped"})
	if err = os.WriteFile(filepath.Join(dir, "runner", "exit.json"), last, 0600); err != nil {
		t.Fatal(err)
	}
	if err = stopRunner(context.Background(), Config{DataDir: dir, Output: &out}); err == nil {
		t.Fatal("stale instance accepted")
	}
}

func TestRunnerStopRedirectIsNotFollowed(t *testing.T) {
	targetCalled := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { targetCalled = true }))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "runner"), 0700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(runnerControlEndpoint{Address: strings.TrimPrefix(redirect.URL, "http://"), Token: strings.Repeat("a", 64), Instance: strings.Repeat("b", 32), DataDir: dir})
	if err := os.WriteFile(filepath.Join(dir, "runner", "control.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := stopRunner(context.Background(), Config{DataDir: dir, Output: &bytes.Buffer{}}); err == nil {
		t.Fatal("redirect accepted")
	}
	if targetCalled {
		t.Fatal("bearer redirect followed")
	}
}

func TestRunnerStopMissingEndpointDoesNotTrustOldExit(t *testing.T) {
	dir := t.TempDir()
	control, err := startRunnerControl(dir, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer control.finish(errors.New("fixture incomplete"))
	if err = os.Remove(filepath.Join(dir, "runner", "control.json")); err != nil {
		t.Fatal(err)
	}
	if err = stopRunner(context.Background(), Config{DataDir: dir, Output: &bytes.Buffer{}}); err == nil {
		t.Fatal("running exit record accepted")
	}
}

func TestRunnerStopCanceledRequestIsUnconfirmed(t *testing.T) {
	dir := t.TempDir()
	control, err := startRunnerControl(dir, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer control.finish(nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err = stopRunner(ctx, Config{DataDir: dir, Output: &bytes.Buffer{}}); err == nil || strings.Contains(err.Error(), control.endpoint.Token) {
		t.Fatal("canceled request accepted or leaked token")
	}
}

func TestRunnerStopUnpairedLifecycle(t *testing.T) {
	dir := t.TempDir()
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- Run(context.Background(), Config{Kind: Runner, DataDir: dir, Ready: func(Info) { close(ready) }})
	}()
	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("runner not ready")
	}
	if err := Run(context.Background(), Config{Kind: RunnerStop, DataDir: dir, Output: &bytes.Buffer{}}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "runner", "exit.json")); err != nil {
		t.Fatal(err)
	}
}
