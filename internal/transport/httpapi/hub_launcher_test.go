package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"agentrepo/internal/hubctl"
)

type fakeHubLauncher struct {
	status   hubctl.Status
	startErr error
	stopErr  error
	started  hubctl.Spec
}

func (f *fakeHubLauncher) Start(_ context.Context, spec hubctl.Spec) (hubctl.Status, error) {
	f.started = spec
	if f.startErr != nil {
		return f.status, f.startErr
	}
	f.status = hubctl.Status{State: hubctl.StateRunning, Port: spec.Port, URL: "http://127.0.0.1:7434", DataDir: spec.DataDir}
	return f.status, nil
}

func (f *fakeHubLauncher) Stop(context.Context) (hubctl.Status, error) {
	if f.stopErr != nil {
		return f.status, f.stopErr
	}
	f.status = hubctl.Status{State: hubctl.StateStopped}
	return f.status, nil
}

func (f *fakeHubLauncher) Status() hubctl.Status   { return f.status }
func (f *fakeHubLauncher) Refresh(context.Context) {}
func (f *fakeHubLauncher) Defaults() (int, string) {
	return 7434, "D:\\agentrepo-hub"
}

func TestHubLauncherStatusReportsDefaults(t *testing.T) {
	launcher := &fakeHubLauncher{status: hubctl.Status{State: hubctl.StateStopped}}
	s := &Server{AllowedHosts: Hosts("7433"), HubLauncher: launcher}
	w := serve(t, s, "GET", "/api/hub-launcher", "127.0.0.1:7433", "", "", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s", w.Code, w.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["state"] != "stopped" || payload["defaultPort"] != float64(7434) {
		t.Fatalf("payload = %+v", payload)
	}
}

func TestHubLauncherStartAndStop(t *testing.T) {
	launcher := &fakeHubLauncher{}
	s := &Server{AllowedHosts: Hosts("7433"), HubLauncher: launcher}
	body := `{"port":7434,"dataDir":"D:\\agentrepo-hub","password":"password1"}`
	w := serve(t, s, "POST", "/api/hub-launcher/start", "127.0.0.1:7433", "", "", "application/json", body)
	if w.Code != http.StatusOK {
		t.Fatalf("start = %d %s", w.Code, w.Body.String())
	}
	if launcher.started.Port != 7434 || launcher.started.Password != "password1" {
		t.Fatalf("started = %+v", launcher.started)
	}
	if w := serve(t, s, "POST", "/api/hub-launcher/stop", "127.0.0.1:7433", "", "", "application/json", "{}"); w.Code != http.StatusOK {
		t.Fatalf("stop = %d %s", w.Code, w.Body.String())
	}
}

func TestHubLauncherErrorsMapToStatus(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"invalid", hubctl.ErrInvalid, http.StatusBadRequest},
		{"busy", hubctl.ErrBusy, http.StatusConflict},
		{"port", hubctl.ErrPortInUse, http.StatusConflict},
		{"unknown", errors.New("boom"), http.StatusInternalServerError},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			s := &Server{AllowedHosts: Hosts("7433"), HubLauncher: &fakeHubLauncher{startErr: test.err}}
			body := `{"port":7434,"dataDir":"D:/hub","password":"password1"}`
			w := serve(t, s, "POST", "/api/hub-launcher/start", "127.0.0.1:7433", "", "", "application/json", body)
			if w.Code != test.want {
				t.Fatalf("code = %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestHubLauncherUnavailableWithoutLocalLauncher(t *testing.T) {
	s := &Server{AllowedHosts: Hosts("7433")}
	for _, request := range []struct {
		method, path string
	}{
		{"GET", "/api/hub-launcher"},
		{"POST", "/api/hub-launcher/start"},
		{"POST", "/api/hub-launcher/stop"},
	} {
		w := serve(t, s, request.method, request.path, "127.0.0.1:7433", "", "", "application/json", "{}")
		if w.Code != http.StatusNotFound {
			t.Fatalf("%s %s = %d", request.method, request.path, w.Code)
		}
	}
}
