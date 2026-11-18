package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"
)

func pickerTestServer(picker func(context.Context) (string, error)) *Server {
	return &Server{AllowedHosts: Hosts("7433"), DirectoryPicker: picker}
}

func startPicker(t *testing.T, s *Server) string {
	t.Helper()
	w := serve(t, s, "POST", "/api/pick-directory", "127.0.0.1:7433", "", "", "application/json", "{}")
	if w.Code != http.StatusOK {
		t.Fatalf("start picker: %d %s", w.Code, w.Body.String())
	}
	var started struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &started); err != nil {
		t.Fatalf("decode start: %v", err)
	}
	if started.ID == "" || started.Status != "pending" {
		t.Fatalf("started = %+v", started)
	}
	return started.ID
}

func readPicker(t *testing.T, s *Server, id string) map[string]string {
	t.Helper()
	w := serve(t, s, "GET", "/api/pick-directory/"+id, "127.0.0.1:7433", "", "", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status picker: %d %s", w.Code, w.Body.String())
	}
	var payload map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	return payload
}

func waitPicker(t *testing.T, s *Server, id string) map[string]string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		payload := readPicker(t, s, id)
		if payload["status"] != "pending" {
			return payload
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("picker %s stayed pending", id)
	return nil
}

func TestPickDirectoryReturnsSelectedPath(t *testing.T) {
	release := make(chan string, 1)
	s := pickerTestServer(func(context.Context) (string, error) {
		return <-release, nil
	})
	id := startPicker(t, s)
	if got := readPicker(t, s, id)["status"]; got != "pending" {
		t.Fatalf("before release = %q", got)
	}
	release <- "D:\\work\\demo"
	payload := waitPicker(t, s, id)
	if payload["status"] != "selected" || payload["path"] != "D:\\work\\demo" {
		t.Fatalf("payload = %+v", payload)
	}
}

func TestPickDirectoryCanceledAndFailed(t *testing.T) {
	t.Run("canceled", func(t *testing.T) {
		s := pickerTestServer(func(context.Context) (string, error) {
			return "", nil
		})
		payload := waitPicker(t, s, startPicker(t, s))
		if payload["status"] != "canceled" || payload["path"] != "" {
			t.Fatalf("payload = %+v", payload)
		}
	})
	t.Run("failed", func(t *testing.T) {
		s := pickerTestServer(func(context.Context) (string, error) {
			return "", errors.New("zenity 不可用")
		})
		payload := waitPicker(t, s, startPicker(t, s))
		if payload["status"] != "failed" || payload["error"] == "" {
			t.Fatalf("payload = %+v", payload)
		}
	})
}

func TestPickDirectoryRejectsSecondDialogAndUnknownID(t *testing.T) {
	release := make(chan string, 1)
	s := pickerTestServer(func(context.Context) (string, error) {
		return <-release, nil
	})
	id := startPicker(t, s)
	w := serve(t, s, "POST", "/api/pick-directory", "127.0.0.1:7433", "", "", "application/json", "{}")
	if w.Code != http.StatusConflict {
		t.Fatalf("second start = %d %s", w.Code, w.Body.String())
	}
	release <- "D:/work"
	waitPicker(t, s, id)

	w = serve(t, s, "GET", "/api/pick-directory/missing", "127.0.0.1:7433", "", "", "", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing id = %d", w.Code)
	}
}

func TestPickDirectoryUnavailableWithoutAPicker(t *testing.T) {
	s := &Server{AllowedHosts: Hosts("7433")}
	w := serve(t, s, "POST", "/api/pick-directory", "127.0.0.1:7433", "", "", "application/json", "{}")
	if w.Code != http.StatusNotFound {
		t.Fatalf("no picker = %d %s", w.Code, w.Body.String())
	}
}
