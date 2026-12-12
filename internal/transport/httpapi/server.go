package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/coder/websocket"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"agentrepo/internal/access"
	"agentrepo/internal/agentstate"
	auth "agentrepo/internal/auth"
	"agentrepo/internal/devices"
	"agentrepo/internal/promptattachments"
	sessions "agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	terminal "agentrepo/internal/terminal"
)

// AgentInfo describes one supported Agent returned by /api/status.
type AgentInfo struct {
	Name    string `json:"name"`
	Display string `json:"display"`
	// Handoff reports whether the Agent can take part in a cross-Agent
	// handoff, so the UI offers only targets the Hub accepts.
	Handoff bool `json:"handoff"`
}

// Server wires the session directory to the local HTTP surface.
//
// Sessions is the directory, attribute and history implementation used by local and
// hub mode; the HTTP layer knows no other data source. Terminal is the launch
// registry.
//
// Auth and Devices are nil in local mode. Hub mode sets both, and every API
// route except login, status and pairing redemption then requires a session.
type Server struct {
	bindingMu         sync.Mutex
	lastBindingScan   time.Time
	relayMu           sync.Mutex
	relays            map[string]*remoteRun
	relaySessions     map[string]*remoteRun
	remoteSockets     map[*websocket.Conn]bool
	Executions        *sessions.Executions
	Approvals         ApprovalService
	PromptAttachments *promptattachments.Store
	Protocol          *lineage.Service
	Recovery          *lineage.RecoveryService
	StateEngine       *agentstate.Engine
	// NativeStateCapabilities names optional native-state behavior this process
	// implements. app sets it from the engine it actually built; a v1 engine
	// leaves it empty so an unsupported manifest is rejected explicitly.
	NativeStateCapabilities []string
	// Agents lists catalogue Agents in UI presentation order.
	Agents   []AgentInfo
	Sessions SessionDirectory
	// SessionKeys, when non-nil, authorizes exactly one session key at a time
	// for the terminal/execution hot paths. app injects an implementation backed
	// by an exact-key session read; a nil field keeps the historical
	// full-directory snapshot decision so behaviour is unchanged until wiring.
	SessionKeys SessionKeyAuthorizer
	Streams     sessions.StreamOpener
	Blobs       ContentService
	Terminal    TerminalService
	Activity    ActivityReader
	// DirectoryPicker opens the host's native folder chooser. Local mode sets
	// it; hub and runner modes leave it nil so the routes stay unavailable.
	DirectoryPicker func(context.Context) (string, error)
	pickerMu        sync.Mutex
	pickerJobs      map[string]*pickerJob
	pickerActive    bool
	// HubLauncher starts a Hub child process from Local mode. Hub and runner
	// modes leave it nil so the launch routes stay unavailable.
	HubLauncher HubLauncher
	// TailscaleProxy configures a proxy client's bypass list so the Tailscale
	// MagicDNS origin stays reachable. Local mode sets it; hub and runner leave it nil.
	TailscaleProxy TailscaleProxy
	// LocalWorktrees manages ordinary Git worktrees on this machine. Local mode
	// sets it; hub and runner leave it nil so the routes stay unavailable.
	LocalWorktrees LocalWorktreeService
	// Handoffs is the administrator capability for cross-agent handoff
	// records. Hub mode sets it; local and verify leave it nil.
	Handoffs HandoffService
	// HandoffDevices is the Runner-scoped capability. It only answers for the
	// device recorded on each handoff and is never usable by an administrator.
	HandoffDevices HandoffDeviceService
	Assets         fs.FS
	// hostMu guards AllowedHosts and TailnetDomains. The Hub starts serving the
	// loopback listener before the embedded tailnet node finishes enrolling, so
	// the tailnet domain is installed while request handlers are already reading
	// these maps. request-time reads take hostMu.RLock; AddTailnetDomain is the
	// only supported mutation once Handler() starts serving. Startup-time writes
	// (public origin hosts installed by the composition root before Serve) are
	// safe because no handler can observe the maps yet.
	hostMu       sync.RWMutex
	AllowedHosts map[string]bool
	// PublicOrigins is the hub allow-list of external origins (scheme://host:port).
	// Local mode leaves it nil so the loopback http rule stays unchanged.
	// It is installed before serving and never mutated afterwards.
	PublicOrigins map[string]bool
	// TailnetDomains are the embedded node's certificate domains. An HTTPS Origin
	// on one of them is accepted without listing it in PublicOrigins, because the
	// Hub itself terminates that TLS listener. Guarded by hostMu.
	TailnetDomains map[string]bool
	// TrustTailscaleServe is the legacy field name for an explicitly trusted
	// same-host loopback HTTPS proxy (Tailscale Serve, Caddy, nginx, ...).
	// It never enables identity-based login or forwarded-header inference.
	TrustTailscaleServe bool
	loginLimitOnce      sync.Once
	loginLimits         *loginLimiter
	loginLimitErr       error
	Auth                AuthService
	Devices             DeviceService
	Events              EventService
	// runners counts control-channel handlers that passed the closing check.
	// Shutdown waits for them after the sockets are closed; http.Server.Shutdown
	// does not track hijacked connections, and their request context is not
	// cancelled.
	runners                 sync.WaitGroup
	promptCommandMu         sync.Mutex
	promptCommands          map[string]chan devices.Presence
	promptWaiters           map[string]chan devices.PromptAttachment
	executionMu             sync.Mutex
	nextExecutionConnection uint64
	executionConnections    map[string]uint64
	// requests includes ordinary HTTP handlers and hijacked terminal proxies.
	// It is joined even if http.Server.Shutdown reaches its timeout.
	requests sync.WaitGroup
	// closeMu guards closing. A handler adds itself to runners only while
	// closing is false, under this lock, so shutdown cannot observe a zero
	// count and then have a late handler touch SQLite.
	closeMu sync.Mutex
	closing bool
	// afterRunner, when set, runs at the end of a control handler before the
	// handler is marked finished. Tests hold it open to prove shutdown waits.
	afterRunner func()
}

// directory is the one call path for every session read. A server without a
// directory (for example a terminal-only test) answers with an empty one.
func (s *Server) directory() SessionDirectory {
	if s.Sessions != nil {
		return s.Sessions
	}
	return emptyDirectory{}
}

// terminalScope states exactly what the launch registry protects.
const terminalScope = "仅管理 AgentRepo 打开的原生终端；不接管外部已启动的终端"

// markClosing stops new control handlers from registering. It is safe to call
// more than once. BeginShutdown and WaitRunners both call it.
func (s *Server) markClosing() {
	if s == nil {
		return
	}
	s.closeMu.Lock()
	s.closing = true
	s.closeMu.Unlock()
}

// BeginShutdown refuses new control handlers and drops sockets that are already
// registered. It does not wait. Call it before http.Server.Shutdown, then call
// WaitRunners after Shutdown returns so a handler that already registered is
// finished before SQLite is closed.
func (s *Server) BeginShutdown() {
	if s == nil {
		return
	}
	s.markClosing()
	s.closeRemoteSockets()
	if s.Devices != nil {
		s.Devices.CloseAll()
	}
}

// trackRunner registers the caller with shutdown. It returns false once
// closing is set, and the caller must not touch the database in that case.
// The check and the Add share closeMu so they cannot race with markClosing.
func (s *Server) trackRunner() bool {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.closing {
		return false
	}
	s.runners.Add(1)
	return true
}

// WaitRunners closes every control socket and blocks until registered handlers
// return. Hub shutdown calls it before closing SQLite. Handlers that have not
// yet registered observe the closing flag and return without using the database.
func (s *Server) WaitRunners() {
	if s == nil {
		return
	}
	s.markClosing()
	if s.Devices != nil {
		s.Devices.CloseAll()
	}
	s.runners.Wait()
}

// WaitHandlers joins every admitted handler before its dependencies are closed.
func (s *Server) WaitHandlers() {
	s.markClosing()
	s.requests.Wait()
}

func (s *Server) trackRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.closeMu.Lock()
		if s.closing {
			s.closeMu.Unlock()
			fail(w, http.StatusServiceUnavailable, "服务正在停止")
			return
		}
		s.requests.Add(1)
		s.closeMu.Unlock()
		defer s.requests.Done()
		if isExecutionPath(r.URL.Path) {
			if r.Context().Err() != nil {
				fail(w, http.StatusRequestTimeout, "请求已取消")
				return
			}
			// Finish admitted execution requests, including token/scope queries.
			// The pinned SQLite driver's SELECT cancellation race can leak a
			// statement; shutdown joins this handler before closing the database.
			// Mutations are idempotent if the caller loses its response.
			r = r.WithContext(context.WithoutCancel(withStreamRequestContext(r.Context())))
		}
		next.ServeHTTP(w, r)
	})
}

// Hosts builds the loopback Host allow-list for the port actually bound.
func Hosts(port string) map[string]bool {
	return map[string]bool{
		fmt.Sprintf("127.0.0.1:%s", port): true,
		fmt.Sprintf("localhost:%s", port): true,
	}
}

// normalizeHostDomain lower-cases one certificate domain and strips the trailing
// root dot, so the same name configured in any spelling matches one entry.
func normalizeHostDomain(raw string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), ".")
}

// AddTailnetDomain registers one embedded-node certificate domain after the Hub
// has already started serving. It is safe to call concurrently with request
// handlers: the tailnet domain list and the Host allow-list are updated in one
// critical section, under the same lock every request-time read takes. The
// domain is normalized (trim, lower-case, trailing dot removed) and adding the
// same domain twice has no effect.
func (s *Server) AddTailnetDomain(domain string) {
	domain = normalizeHostDomain(domain)
	if domain == "" {
		return
	}
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	if s.TailnetDomains == nil {
		s.TailnetDomains = map[string]bool{}
	}
	s.TailnetDomains[domain] = true
	if s.AllowedHosts == nil {
		s.AllowedHosts = map[string]bool{}
	}
	// HTTPS on the tailnet listener always uses port 443, but a Host header may
	// omit the default port, so both spellings are allowed, as before.
	s.AllowedHosts[domain] = true
	s.AllowedHosts[domain+":443"] = true
}

// hostAllowed reports whether a request Host header is in the allow-list.
func (s *Server) hostAllowed(host string) bool {
	s.hostMu.RLock()
	defer s.hostMu.RUnlock()
	return s.AllowedHosts[normalizeHostDomain(host)]
}

// tailnetDomainAllowed reports whether name is one of the embedded node's
// certificate domains. Callers that need "any domain configured" separately use
// hasTailnetDomains: the http same-host rule only downgrades a configured name.
func (s *Server) tailnetDomainAllowed(name string) bool {
	s.hostMu.RLock()
	defer s.hostMu.RUnlock()
	return s.TailnetDomains[normalizeHostDomain(name)]
}

func (s *Server) hasTailnetDomains() bool {
	s.hostMu.RLock()
	defer s.hostMu.RUnlock()
	return len(s.TailnetDomains) > 0
}

// Handler returns the complete HTTP handler, including the local-access and
// JSON-only request guards.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/hub/projects", s.hubProjects)
	mux.HandleFunc("POST /api/hub/projects", s.hubProjectCreate)
	mux.HandleFunc("PATCH /api/hub/projects/{id}", s.hubProjectRename)
	mux.HandleFunc("DELETE /api/hub/projects/{id}", s.hubProjectDelete)
	mux.HandleFunc("POST /api/hub/projects/commands", s.hubWorkspaceCommand)
	mux.HandleFunc("POST /api/hub/projects/observations", s.hubWorkspaceObservations)
	mux.HandleFunc("GET /api/hub/sessions", s.hubSessions)
	mux.HandleFunc("POST /api/hub/sessions", s.hubSessions)
	mux.HandleFunc("GET /api/hub/handoffs", s.hubHandoffs)
	mux.HandleFunc("POST /api/hub/handoffs", s.hubHandoffs)
	// The literal "assigned" route is more specific than the {id} wildcard, so
	// it wins for the Runner task feed.
	mux.HandleFunc("GET /api/hub/handoffs/assigned", s.hubHandoffAssigned)
	mux.HandleFunc("GET /api/hub/handoffs/{id}/status", s.hubHandoffDeviceStatus)
	mux.HandleFunc("GET /api/hub/handoffs/{id}/summary", s.hubHandoffSummary)
	mux.HandleFunc("POST /api/hub/handoffs/{id}/summary", s.hubHandoffSummary)
	mux.HandleFunc("GET /api/hub/handoffs/{id}", s.hubHandoff)
	mux.HandleFunc("POST /api/hub/handoffs/{id}", s.hubHandoff)
	mux.HandleFunc("DELETE /api/hub/sessions/{id}", s.hubSessionDelete)
	mux.HandleFunc("POST /api/hub/sessions/{id}/commands", s.hubSessionCommand)
	mux.HandleFunc("GET /api/hub/sessions/{id}/objects/{sha}", s.hubSessionPackage)
	mux.HandleFunc("GET /api/hub/candidates", s.hubCandidates)
	mux.HandleFunc("POST /api/hub/candidates", s.hubCandidates)
	mux.HandleFunc("POST /api/hub/scan", s.hubScan)
	mux.HandleFunc("POST /api/hub/listening", s.hubListening)
	mux.HandleFunc("POST /api/hub/protocol/actions", s.protocolAction)
	mux.HandleFunc("GET /api/hub/protocol/snapshot", s.protocolSnapshot)
	mux.HandleFunc("GET /api/hub/protocol/lineages/{id}", s.protocolState)
	mux.HandleFunc("GET /api/hub/protocol/lineages/{id}/history", s.protocolHistory)
	mux.HandleFunc("GET /api/hub/protocol/lineages/{id}/live-status", s.protocolLiveStatus)
	mux.HandleFunc("GET /api/hub/protocol/lineages/{id}/live/search", s.protocolLiveSearch)
	mux.HandleFunc("GET /api/hub/protocol/lineages/{id}/live/{kind}", s.protocolLiveItems)
	mux.HandleFunc("GET /api/hub/protocol/recovery/keys", s.recoveryListKeys)
	mux.HandleFunc("POST /api/hub/protocol/recovery/keys", s.recoveryRegisterKey)
	mux.HandleFunc("POST /api/hub/protocol/recovery/keys/{id}/revoke", s.recoveryRevokeKey)
	mux.HandleFunc("GET /api/hub/protocol/recovery/profiles", s.recoveryListProfiles)
	mux.HandleFunc("POST /api/hub/protocol/recovery/profiles", s.recoveryRegisterProfile)
	mux.HandleFunc("POST /api/hub/protocol/recovery/profiles/{id}/{version}/revoke", s.recoveryRevokeProfile)
	mux.HandleFunc("POST /api/hub/protocol/recovery/acceptances/{id}/revoke", s.recoveryRevokeAcceptance)
	mux.HandleFunc("POST /api/hub/protocol/recovery/challenges", s.recoveryIssueChallenge)
	mux.HandleFunc("POST /api/hub/protocol/recovery/tasks/{id}/attestation", s.recoverySubmitAttestation)
	mux.HandleFunc("GET /api/hub/protocol/recovery/tasks", s.recoveryListTasks)
	mux.HandleFunc("GET /api/hub/protocol/recovery/tasks/{id}", s.recoveryTask)
	mux.HandleFunc("POST /api/hub/executions/{key}", s.execution)
	mux.HandleFunc("GET /api/hub/executions", s.listExecutions)
	mux.HandleFunc("GET /api/hub/executions/{key}/package/{sha256}", s.transferPackage)
	mux.HandleFunc("GET /api/hub/executions/{key}/relay", s.remoteRelay)
	mux.HandleFunc("GET /api/hub/executions/{key}/terminal", s.remoteTerminal)
	mux.HandleFunc("POST /api/hub/executions/{key}/approvals", s.approvalCreate)
	mux.HandleFunc("GET /api/hub/executions/{key}/approvals", s.approvalList)
	mux.HandleFunc("POST /api/hub/executions/{key}/approvals/{id}/decision", s.approvalDecision)
	mux.HandleFunc("POST /api/hub/executions/{key}/approvals/{id}/confirm", s.approvalConfirm)
	mux.HandleFunc("GET /api/client-policy", s.clientPolicy)
	mux.HandleFunc("POST /api/client-policy", s.clientPolicy)
	mux.HandleFunc("GET /api/sessions", s.listSessions)
	mux.HandleFunc("GET /api/repos", s.listRepositories)
	mux.HandleFunc("GET /api/sessions/{key}/history", s.history)
	mux.HandleFunc("GET /api/sessions/{key}/stream", s.sessionStream)
	mux.HandleFunc("GET /api/events", s.events)
	mux.HandleFunc("POST /api/refresh", s.refresh)
	mux.HandleFunc("POST /api/sessions/{key}/open", s.openSession)
	mux.HandleFunc("GET /api/launches/{id}/terminal", s.terminal)
	mux.HandleFunc("POST /api/launches/{id}/acknowledge", s.acknowledge)
	mux.HandleFunc("POST /api/launches/{id}/input", s.terminalInput)
	mux.HandleFunc("POST /api/new", s.newSession)
	mux.HandleFunc("POST /api/pick-directory", s.pickDirectoryStart)
	mux.HandleFunc("GET /api/pick-directory/{id}", s.pickDirectoryStatus)
	mux.HandleFunc("GET /api/hub-launcher", s.hubLauncherStatus)
	mux.HandleFunc("POST /api/hub-launcher/start", s.hubLauncherStart)
	mux.HandleFunc("POST /api/hub-launcher/stop", s.hubLauncherStop)
	mux.HandleFunc("GET /api/local/tailscale-proxy", s.tailscaleProxyStatus)
	mux.HandleFunc("POST /api/local/tailscale-proxy/apply", s.tailscaleProxyApply)
	mux.HandleFunc("POST /api/local/tailscale-proxy/rollback", s.tailscaleProxyRollback)
	mux.HandleFunc("GET /api/local/worktrees", s.localWorktrees)
	mux.HandleFunc("POST /api/local/worktrees", s.localWorktreeCreate)
	mux.HandleFunc("POST /api/local/worktrees/remove", s.localWorktreeRemove)
	mux.HandleFunc("GET /api/status", s.status)
	mux.HandleFunc("PATCH /api/sessions/{key}", s.annotate)
	mux.HandleFunc("GET /api/auth/status", s.authStatus)
	mux.HandleFunc("POST /api/auth/login", s.login)
	mux.HandleFunc("POST /api/auth/logout", s.logout)
	mux.HandleFunc("POST /api/auth/tokens", s.issueToken)
	mux.HandleFunc("GET /api/auth/tokens", s.listTokens)
	mux.HandleFunc("POST /api/auth/tokens/{id}/revoke", s.revokeToken)
	mux.HandleFunc("POST /api/hub/devices/pairing-tokens", s.createPairing)
	mux.HandleFunc("POST /api/hub/devices/pair", s.pairDevice)
	mux.HandleFunc("GET /api/hub/devices", s.listDevices)
	mux.HandleFunc("POST /api/hub/devices/{id}/browse", s.hubDeviceBrowse)
	mux.HandleFunc("POST /api/hub/devices/{id}/workspace/init", s.hubWorkspaceInit)
	mux.HandleFunc("POST /api/hub/devices/{id}/revoke", s.revokeDevice)
	mux.HandleFunc("GET /api/hub/runner/ws", s.runnerSocket)
	mux.HandleFunc("POST /api/hub/sessions/{id}/attachments", s.promptAttachmentUpload)
	mux.HandleFunc("GET /api/hub/sessions/{id}/attachments/{sha}", s.promptAttachmentDownload)
	mux.HandleFunc("POST /api/hub/sessions/{id}/attachments/{sha}/materialize", s.promptAttachmentMaterialize)
	mux.HandleFunc("POST /api/hub/blob-uploads", s.blobUploadInit)
	mux.HandleFunc("GET /api/hub/blob-uploads/{id}", s.blobUploadStatus)
	mux.HandleFunc("PUT /api/hub/blob-uploads/{id}/parts/{n}", s.blobUploadPart)
	mux.HandleFunc("POST /api/hub/blob-uploads/{id}/complete", s.blobUploadComplete)
	mux.HandleFunc("DELETE /api/hub/blob-uploads/{id}", s.blobUploadAbort)
	mux.HandleFunc("GET /api/hub/blobs/{sha256}", s.blobDownload)
	mux.HandleFunc("GET /api/hub/blobs/{sha256}/verify", s.blobVerifyOne)
	mux.HandleFunc("GET /api/hub/content/verify", s.contentVerify)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		fail(w, http.StatusNotFound, "接口不存在")
	})
	if s.Assets != nil {
		mux.Handle("/", http.FileServer(http.FS(s.Assets)))
	} else {
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			fail(w, http.StatusInternalServerError, "网页资源未打包")
		})
	}
	return s.trackRequests(s.guard(s.authenticate(mux)))
}

// isPageNavigation reports a browser top-level document navigation outside the
// API surface. Such a request only loads the app shell; API reads and writes
// still require the same-origin rules above.
func isPageNavigation(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if strings.HasPrefix(r.URL.Path, "/api/") {
		return false
	}
	return r.Header.Get("Sec-Fetch-Mode") == "navigate" &&
		r.Header.Get("Sec-Fetch-Dest") == "document"
}

// guard enforces the local-only security boundary before any route runs.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		// xterm requires per-terminal inline styles; scripts stay same-origin.
		w.Header().Set("Content-Security-Policy",
			"default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; "+
				"img-src 'self' data: blob:; connect-src 'self'; frame-ancestors 'none'; "+
				"base-uri 'none'; form-action 'self'")
		w.Header().Set("Cache-Control", "no-store")

		if !s.hostAllowed(r.Host) {
			fail(w, http.StatusForbidden, "仅允许本机地址访问")
			return
		}
		// Reject anything a browser marks as cross-site or same-site. Only
		// same-origin calls (and non-browser clients without the header) pass.
		// Top-level document navigations are the exception: an ordinary link
		// from Local (same-site, different port) must be able to open the Hub
		// UI. API paths stay guarded, because a URL like /api/client-policy
		// changes state even on GET.
		switch r.Header.Get("Sec-Fetch-Site") {
		case "", "same-origin", "none":
		default:
			if !isPageNavigation(r) {
				fail(w, http.StatusForbidden, "不接受跨站请求")
				return
			}
		}
		if len(r.Header.Values("Origin")) > 1 {
			fail(w, http.StatusForbidden, "请求来源不匹配")
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && !s.originAllowed(r.Host, origin) {
			fail(w, http.StatusForbidden, "请求来源不匹配")
			return
		}
		if s.Auth != nil && s.externalHTTPSRequest(r) && !s.secureSessionCookie(r) {
			fail(w, http.StatusForbidden, "HTTPS 代理来源未获信任")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !isBlobPartUpload(r) && !isPromptAttachmentUpload(r) &&
			!strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
			fail(w, http.StatusUnsupportedMediaType, "请使用 JSON 请求")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) {
	s.listDirectory(w, r, false)
}

func (s *Server) listRepositories(w http.ResponseWriter, r *http.Request) {
	s.listDirectory(w, r, true)
}

func (s *Server) listDirectory(w http.ResponseWriter, r *http.Request, repositoriesOnly bool) {
	repos, limited := s.scope(r)
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))
	var (
		allItems      []sessions.Session
		items         []sessions.Session
		metadataError string
		err           error
	)
	allItems, metadataError, err = s.directory().List()
	if err == nil {
		items = allItems
		if limited {
			items = access.FilterSessions(allItems, repos)
		}
	}
	if err != nil {
		failInternal(w, r, "无法读取会话目录", err)
		return
	}
	if repo != "" {
		matched := access.FilterByRepo(allItems, repo)
		if !limited || auth.FullAccess(repos) {
			items = matched
		} else {
			items = intersectSessions(items, matched)
		}
		if limited && !auth.FullAccess(repos) && len(matched) == 0 {
			denyRepo(w)
			return
		}
		if limited && !auth.FullAccess(repos) && len(items) == 0 {
			denyRepo(w)
			return
		}
	}
	// The metadata file is independent of the native catalog: a damaged file
	// must never hide the catalog. The UI shows metadataError as a warning
	// banner and keeps management actions disabled.
	items = searchSessions(items, r.URL.Query().Get("q"))
	if items == nil {
		items = []sessions.Session{}
	}
	payload := map[string]any{"sessions": items}
	if svc, ok := s.Sessions.(RepositoryDirectory); ok {
		repositories, err := svc.RepositoriesFor(items)
		if err != nil {
			fail(w, http.StatusInternalServerError, "无法读取仓库目录")
			return
		}
		payload["repositories"] = repositories
	} else {
		payload["repositories"] = sessions.AggregateRepositories(items, nil)
	}
	if metadataError != "" {
		payload["metadataError"] = metadataError
	}
	if repositoriesOnly {
		delete(payload, "sessions")
		delete(payload, "metadataError")
	}
	response(w, payload)
}

func intersectSessions(left, right []sessions.Session) []sessions.Session {
	allowed := make(map[string]bool, len(right))
	for _, item := range right {
		allowed[item.DeviceID+"\x00"+item.Key] = true
	}
	out := make([]sessions.Session, 0, len(left))
	for _, item := range left {
		if allowed[item.DeviceID+"\x00"+item.Key] {
			out = append(out, item)
		}
	}
	return out
}

// searchSessions keeps the rows matching a search query. The query is trimmed
// and matched case-insensitively as a substring of the displayed title, the
// native working path and the native session ID; CJK text matches unchanged.
//
// Hidden sessions are included on purpose: the API never hides rows and the
// web UI decides which view may show a match, so a query that only matches
// hidden sessions stays an explicit UI decision instead of a silent miss.
func searchSessions(items []sessions.Session, raw string) []sessions.Session {
	query := strings.ToLower(strings.TrimSpace(raw))
	if query == "" {
		return items
	}
	matches := make([]sessions.Session, 0, len(items))
	for _, item := range items {
		if strings.Contains(strings.ToLower(item.Title), query) ||
			strings.Contains(strings.ToLower(item.CWD), query) ||
			strings.Contains(strings.ToLower(item.ID), query) {
			matches = append(matches, item)
		}
	}
	return matches
}

func (s *Server) refresh(w http.ResponseWriter, r *http.Request) {
	// The request body is optional JSON; only the Content-Type guard matters
	// for this write endpoint.
	warnings, details, err := s.directory().Refresh()
	if err != nil {
		failInternal(w, r, "无法刷新目录", err)
		return
	}
	if warnings == nil {
		warnings = []string{}
	}
	if details == nil {
		details = []sessions.WarningDetail{}
	}
	// Preserve the existing explicit refresh endpoint for Hub administrators.
	// The directory callback only wakes execution; discovery has its own signal.
	if principal, ok := auth.PrincipalFrom(r.Context()); ok && principal.Admin {
		if scanner, ok := s.Devices.(interface{ RequestScan(string) }); ok {
			scanner.RequestScan("")
		}
	}
	// warningDetails carries the same information as a stable machine-readable
	// kind, so clients do not have to parse Chinese messages.
	response(w, map[string]any{
		"warnings":       warnings,
		"warningDetails": details,
	})
}

// openSession resumes one native session in its original working directory.
// Validation failures the user can fix are HTTP 409 with a readable Chinese
// message; the launch itself is returned immediately in the opening state.
func (s *Server) openSession(w http.ResponseWriter, r *http.Request) {
	session, ok, err := s.lookupSession(r, r.PathValue("key"))
	if errors.Is(err, auth.ErrForbidden) {
		denyRepo(w)
		return
	}
	if err != nil {
		failInternal(w, r, "无法读取会话", err)
		return
	}
	if !ok {
		fail(w, http.StatusConflict, "会话不存在或已从目录移除，请刷新后重试")
		return
	}
	if svc, ok := s.Sessions.(RepositoryDirectory); ok && !svc.IsLocalSession(session) {
		fail(w, http.StatusConflict, "远程设备终端尚未接入，请在所属设备上打开")
		return
	}
	if s.Terminal == nil {
		fail(w, http.StatusInternalServerError, "终端功能未启用")
		return
	}
	launch, err := s.Terminal.Launch(session.Key, session.Agent, session.ID, session.CWD, session.Home)
	if err != nil {
		if message, ok := terminal.UserMessage(err); ok {
			failLaunch(w, http.StatusConflict, message, err)
			return
		}
		failInternal(w, r, "无法打开原生终端", err)
		return
	}
	s.notifyChange("launches")
	response(w, launch)
}

// acknowledge clears an unknown launch after the user confirms the original
// terminal window is gone. The confirmation is explicit: a false or missing
// `confirmed` is a 400, never a silent success. Acknowledging never kills a
// process; a launch whose worker still holds the session lock is refused.
func (s *Server) acknowledge(w http.ResponseWriter, r *http.Request) {
	if !s.requireHubAdmin(w, r) {
		return
	}
	if s.Terminal == nil {
		fail(w, http.StatusInternalServerError, "终端功能未启用")
		return
	}
	var body struct {
		Confirmed *bool `json:"confirmed"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	if body.Confirmed == nil || !*body.Confirmed {
		fail(w, http.StatusBadRequest, "请先确认原终端已关闭（请求体需要 confirmed: true）")
		return
	}
	if err := s.Terminal.Acknowledge(r.PathValue("id")); err != nil {
		message, ok := terminal.UserMessage(err)
		if !ok {
			failInternal(w, r, "无法解除终端状态", err)
			return
		}
		if terminal.IsNotFound(err) {
			fail(w, http.StatusNotFound, message)
			return
		}
		failLaunch(w, http.StatusConflict, message, err)
		return
	}
	s.notifyChange("launches")
	response(w, map[string]string{"status": "acknowledged"})
}

// terminal upgrades one launch's browser channel and proxies it to the worker's
// loopback WebSocket. The browser never learns the worker address or token. The
// worker-owned launch registry can only be resolved locally; an unknown or
// already-exited launch answers with a readable JSON 409 before any upgrade.
func (s *Server) terminal(w http.ResponseWriter, r *http.Request) {
	if !s.allowTerminal(w, r) {
		return
	}
	upstream, err := ConnectTerminal(s.Terminal, r.Context(), r.PathValue("id"))
	if err != nil {
		if message, ok := terminal.UserMessage(err); ok {
			fail(w, http.StatusConflict, message)
			return
		}
		fail(w, http.StatusInternalServerError, "无法连接实时终端")
		return
	}
	defer upstream.CloseNow()
	s.proxyBrowser(w, r, upstream)
}

// newSession starts a brand-new Agent session in an existing directory. It
// calls the same Manager.Launch as openSession, with an empty native session
// ID, so the worker/PTY path and the launch registry are shared; only the
// launch key is derived from (agent, normalized cwd), because no native ID
// exists until the Agent writes its first transcript.
//
// Malformed or unsupported input is HTTP 400; a directory or Agent install the
// user can fix is HTTP 409, matching openSession.
func (s *Server) newSession(w http.ResponseWriter, r *http.Request) {
	if !s.requireHubAdmin(w, r) {
		return
	}
	if s.Terminal == nil {
		fail(w, http.StatusInternalServerError, "终端功能未启用")
		return
	}
	var body struct {
		Agent string `json:"agent"`
		CWD   string `json:"cwd"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	agent := strings.TrimSpace(body.Agent)
	if agent == "" {
		fail(w, http.StatusBadRequest, "请选择 Agent（codex 或 claude）")
		return
	}
	if !s.Terminal.Supports(agent) {
		fail(w, http.StatusBadRequest, fmt.Sprintf("不支持的 Agent：%s", agent))
		return
	}
	cwd := strings.TrimSpace(body.CWD)
	abs, err := terminal.PrepareCWD(cwd)
	if err != nil {
		status := http.StatusConflict
		var cwdErr *terminal.CWDError
		if errors.As(err, &cwdErr) {
			switch cwdErr.Problem {
			case terminal.CWDEmpty, terminal.CWDNotAbsolute, terminal.CWDUnresolvable:
				status = http.StatusBadRequest
			}
		}
		fail(w, status, err.Error())
		return
	}
	// The new session inherits the same native home as a resumed one. An
	// unconfigured Agent cannot be launched without guessing where it would
	// write its transcript, so it is a request error, not a launch failure.
	home := ""
	for _, root := range s.directory().Roots() {
		if root.Agent == agent {
			home = root.Home
			break
		}
	}
	if home == "" {
		fail(w, http.StatusBadRequest, fmt.Sprintf("此 Agent 未配置原生目录，无法新建会话：%s", agent))
		return
	}

	launch, err := s.Terminal.Launch("", agent, "", abs, home)
	if err != nil {
		if message, ok := terminal.UserMessage(err); ok {
			failLaunch(w, http.StatusConflict, message, err)
			return
		}
		failInternal(w, r, "无法打开原生终端", err)
		return
	}
	s.notifyChange("launches")
	response(w, launch)
}

// status reports scanned roots and managed launches, including the worker-written
// error text the UI displays. A caller who is not fully granted sees only
// launches inside allowed_repos. Native home paths are omitted for that caller.
func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	repos, limited := s.scope(r)
	scoped := limited && !auth.FullAccess(repos)
	roots := []map[string]string{}
	for _, root := range s.directory().Roots() {
		item := map[string]string{"agent": root.Agent}
		if !scoped {
			item["home"] = root.Home
		}
		roots = append(roots, item)
	}
	launches := []terminal.Launch{}
	if s.Terminal != nil {
		launches = s.Terminal.States()
		launches = s.bindLaunches(r, launches)
	}
	if scoped {
		visible := make([]terminal.Launch, 0, len(launches))
		for _, launch := range launches {
			ok, err := s.launchVisible(r, launch)
			if err != nil {
				failInternal(w, r, "无法读取会话", err)
				return
			}
			if ok {
				visible = append(visible, launch)
			}
		}
		launches = visible
	}
	agents := s.Agents
	if agents == nil {
		agents = []AgentInfo{}
	}
	response(w, map[string]any{
		"roots":         roots,
		"agents":        agents,
		"launches":      launches,
		"time":          time.Now().UTC(),
		"terminalScope": terminalScope,
	})
}

// launchVisible reports whether a scoped caller may see this launch. An empty
// key, a missing session and a session outside the grant are all hidden, so
// the response does not reveal cwd, key or id for those launches.
func (s *Server) launchVisible(r *http.Request, launch terminal.Launch) (bool, error) {
	if launch.Key == "" {
		return false, nil
	}
	_, ok, err := s.lookupSession(r, launch.Key)
	if errors.Is(err, auth.ErrForbidden) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return ok, nil
}

// allowTerminal applies the repository boundary before the launch registry
// answers. A scoped caller gets the same 403 for an unknown launch as for a
// launch outside the grant, so existence does not leak.
func (s *Server) allowTerminal(w http.ResponseWriter, r *http.Request) bool {
	repos, limited := s.scope(r)
	scoped := limited && !auth.FullAccess(repos)
	if s.Terminal == nil {
		if scoped {
			denyRepo(w)
			return false
		}
		fail(w, http.StatusInternalServerError, "终端功能未启用")
		return false
	}
	var launch *terminal.Launch
	for _, item := range s.Terminal.States() {
		if item.ID == r.PathValue("id") {
			copied := item
			launch = &copied
			break
		}
	}
	if launch == nil {
		if scoped {
			denyRepo(w)
			return false
		}
		return true
	}
	if !scoped {
		return true
	}
	if launch.Key == "" {
		denyRepo(w)
		return false
	}
	_, _, err := s.lookupSession(r, launch.Key)
	if errors.Is(err, auth.ErrForbidden) {
		denyRepo(w)
		return false
	}
	if err != nil {
		failInternal(w, r, "无法读取会话", err)
		return false
	}
	return true
}

// history serves one page of a session, newest first. before is the byte
// cursor of the previous page; omitting it starts at the newest page.
func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	before := int64(0)
	if query := r.URL.Query().Get("before"); query != "" {
		value, err := strconv.ParseInt(query, 10, 64)
		if err != nil || value < 0 {
			fail(w, http.StatusBadRequest, "历史游标无效")
			return
		}
		before = value
	}

	session, found, err := s.lookupSession(r, r.PathValue("key"))
	if errors.Is(err, auth.ErrForbidden) {
		denyRepo(w)
		return
	}
	if err != nil {
		failInternal(w, r, "无法读取会话", err)
		return
	}
	if !found {
		fail(w, http.StatusNotFound, "找不到会话，请刷新目录")
		return
	}
	history, found, err := s.directory().History(session.Key, before)
	if err == nil && !found {
		repos, limited := s.scope(r)
		if limited && !auth.FullAccess(repos) {
			denyRepo(w)
			return
		}
		fail(w, http.StatusNotFound, "找不到会话，请刷新目录")
		return
	}
	switch {
	case err == nil:
		response(w, history)
	case errors.Is(err, sessions.ErrStaleCursor):
		fail(w, http.StatusConflict, "历史游标已失效，请重新打开会话")
	case errors.Is(err, os.ErrNotExist):
		fail(w, http.StatusConflict, "会话文件已不存在，请刷新目录")
	default:
		fail(w, http.StatusInternalServerError, "无法读取会话历史")
	}
}

// annotate applies the user-managed attributes of one session. Omitted fields
// keep their current value; a present but blank title clears the override and
// returns the native title.
func (s *Server) annotate(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	dir := s.directory()
	current, ok, err := s.lookupSession(r, key)
	if errors.Is(err, auth.ErrForbidden) {
		denyRepo(w)
		return
	}
	if err != nil {
		failInternal(w, r, "无法读取会话", err)
		return
	}
	if !ok {
		fail(w, http.StatusNotFound, "会话不存在")
		return
	}
	annotation, err := dir.Annotation(key)
	if errors.Is(err, sessions.ErrUnavailable) {
		fail(w, http.StatusServiceUnavailable, "管理属性存储未就绪")
		return
	}
	if err != nil {
		failInternal(w, r, "无法读取管理属性", err)
		return
	}

	var body struct {
		Title    *string `json:"title"`
		Favorite *bool   `json:"favorite"`
		Hidden   *bool   `json:"hidden"`
	}
	if !readJSON(w, r, &body) {
		return
	}

	if body.Title != nil {
		title := strings.TrimSpace(*body.Title)
		if utf8.RuneCountInString(title) > 200 {
			fail(w, http.StatusBadRequest, "显示名称不能超过 200 字")
			return
		}
		annotation.Title = title
	}
	if body.Favorite != nil {
		annotation.Favorite = *body.Favorite
	}
	if body.Hidden != nil {
		annotation.Hidden = *body.Hidden
	}

	if err := dir.SetAnnotation(key, annotation); err != nil {
		if errors.Is(err, sessions.ErrMetadataCorrupt) {
			fail(w, http.StatusConflict, err.Error())
			return
		}
		if errors.Is(err, sessions.ErrUnavailable) {
			fail(w, http.StatusServiceUnavailable, "管理属性存储未就绪")
			return
		}
		failInternal(w, r, "管理属性保存失败", err)
		return
	}
	updated, err := dir.Apply(current)
	if err != nil {
		failInternal(w, r, "管理属性保存失败", err)
		return
	}
	s.notifyChange("directory")
	response(w, updated)
}

func readJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		fail(w, http.StatusBadRequest, "请求内容不是有效的 JSON")
		return false
	}
	// Reject trailing data so a malformed body cannot be half-applied.
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		fail(w, http.StatusBadRequest, "请求内容不是有效的 JSON")
		return false
	}
	return true
}

func response(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(value)
}

func fail(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

// failInternal records the real cause server-side and answers one generic
// message. Internal store errors, filesystem paths and credentials must never
// reach a remote client through a 5xx response body.
func failInternal(w http.ResponseWriter, r *http.Request, message string, err error) {
	method, path := "", ""
	if r != nil && r.URL != nil {
		method, path = r.Method, r.URL.Path
	}
	log.Printf("httpapi: %s %s: %v", method, path, err)
	fail(w, http.StatusInternalServerError, message)
}

// requireHubAdmin makes host-only terminal management administrator-only in Hub
// mode. Local mode has no authenticator: that process is the machine owner.
func (s *Server) requireHubAdmin(w http.ResponseWriter, r *http.Request) bool {
	if s.Auth == nil {
		return true
	}
	_, ok := s.requireAdmin(w, r)
	return ok
}

// failLaunch adds the blocking launch to the shared error shape. The UI reads
// launchId to offer "查看实时终端" instead of restarting the session.
func failLaunch(w http.ResponseWriter, status int, message string, err error) {
	payload := map[string]any{"error": message}
	if reason := terminal.FailureReason(err); reason != "" {
		payload["reason"] = reason
	}
	if launchID, launchStatus, ok := terminal.ConflictDetails(err); ok {
		if launchID != "" {
			payload["launchId"] = launchID
		}
		if launchStatus != "" {
			payload["status"] = launchStatus
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
