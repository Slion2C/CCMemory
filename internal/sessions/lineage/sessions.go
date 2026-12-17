package lineage

import (
	"context"
	"errors"
	"sort"
	"strings"

	"agentrepo/internal/platform/pathidentity"
	"agentrepo/internal/sessions"
)

// Sessions lists promoted and original sessions, excluding parked streams. Product metadata
// lives in its state so there is no parallel session table.
func (s *Service) Sessions(ctx context.Context, caller Caller) ([]SessionView, error) {
	out := []SessionView{}
	var changed []State
	err := s.readTransaction(ctx, func(tx ReadTransaction) error {
		if caller.Principal == "" {
			return ErrForbidden
		}
		states, err := tx.States()
		if err != nil {
			return err
		}
		copies, err := tx.Copies()
		if err != nil {
			return err
		}
		rows, err := tx.Listening("")
		if err != nil {
			return err
		}
		for _, state := range states {
			if state.HiddenBranch() || !visible(caller, state.RepoKey) {
				continue
			}
			// A display repair (fork metadata, expired lease) is sampled in
			// memory; persistReadFences commits the states it actually changed
			// after this read, so an idle list poll never touches the writer.
			before, err := persistedStateKey(state)
			if err != nil {
				return err
			}
			if err = inheritForkMetadata(tx, &state); err != nil {
				return err
			}
			if err = Expire(tx, &state, s.now().UTC()); err != nil {
				return err
			}
			after, err := persistedStateKey(state)
			if err != nil {
				return err
			}
			if after != before {
				changed = append(changed, state)
			}
			view := SessionView{Branches: branchViews(states, state.ID, s.now().UTC()), State: state, RepoKey: state.RepoKey, Workspace: workspaceFor(state, rows), Copies: []Copy{}}
			view.ID = state.ID
			view.Title, view.Agent = sessionMetadata(state, s.agents)
			view.UpdatedAt = state.UpdatedAt
			for _, copy := range copies {
				if copy.LineageID == state.ID {
					view.Copies = append(view.Copies, copy)
				}
			}
			out = append(out, view)
		}
		sort.Slice(out, func(i, j int) bool {
			if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
				return out[i].UpdatedAt.After(out[j].UpdatedAt)
			}
			return out[i].ID < out[j].ID
		})
		return nil
	})
	if err == nil {
		err = s.persistReadFences(ctx, changed, true)
	}
	return out, err
}

func (s *Service) Session(ctx context.Context, caller Caller, id string) (SessionView, error) {
	var view SessionView
	var changed []State
	err := s.readTransaction(ctx, func(tx ReadTransaction) error {
		state, err := tx.State(id)
		if err != nil {
			return err
		}
		if state.HiddenBranch() {
			return ErrMissing
		}
		if !visible(caller, state.RepoKey) {
			return ErrForbidden
		}
		before, err := persistedStateKey(state)
		if err != nil {
			return err
		}
		if err = inheritForkMetadata(tx, &state); err != nil {
			return err
		}
		if err = Expire(tx, &state, s.now().UTC()); err != nil {
			return err
		}
		after, err := persistedStateKey(state)
		if err != nil {
			return err
		}
		if after != before {
			changed = append(changed, state)
		}
		copies, err := tx.Copies()
		if err != nil {
			return err
		}
		rows, err := tx.Listening("")
		if err != nil {
			return err
		}
		states, err := tx.States()
		if err != nil {
			return err
		}
		view = SessionView{Branches: branchViews(states, state.ID, s.now().UTC()), ID: state.ID, RepoKey: state.RepoKey, Workspace: workspaceFor(state, rows), State: state, Copies: []Copy{}}
		view.Title, view.Agent = sessionMetadata(state, s.agents)
		view.UpdatedAt = state.UpdatedAt
		for _, copy := range copies {
			if copy.LineageID == state.ID {
				view.Copies = append(view.Copies, copy)
			}
		}
		return nil
	})
	if err == nil {
		err = s.persistReadFences(ctx, changed, true)
	}
	return view, err
}

// CreateSession creates an empty logical session. It does not start anything.
func (s *Service) CreateSession(ctx context.Context, caller Caller, id, title, agent string, projectIDs ...string) (SessionView, error) {
	if !caller.Admin || !productID(id) || agent == "" || (s.agents != nil && !s.agents.Supported(agent)) {
		return SessionView{}, ErrForbidden
	}
	if title == "" {
		title = "新会话"
	}
	projectID := ""
	if len(projectIDs) > 0 {
		projectID = strings.TrimSpace(projectIDs[0])
	}
	var state State
	err := s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		if projectID != "" {
			catalog, err := migrateWorkspaceCatalog(tx, s.now().UTC())
			if err != nil {
				return err
			}
			p, ok := catalog.Projects[projectID]
			if !ok || !projectVisible(caller, p) {
				return ErrForbidden
			}
		}
		old, err := tx.State(id)
		if err == nil {
			wantTitle, wantAgent := sessionMetadata(old, s.agents)
			if wantAgent != agent || wantTitle != title || (projectID != "" && old.ProjectID != projectID) {
				return ErrConflict
			}
			state = old
			return nil
		}
		if !errors.Is(err, ErrMissing) {
			return err
		}
		now := s.now().UTC()
		state = State{ID: id, RepoKey: "local:hub:" + id, ProjectID: projectID, Title: title, Agent: agent, UpdatedAt: now, HistoryHead: EmptyHead(), Runs: map[string]Run{}, Checkpoints: map[string]Checkpoint{}, IssuedClaims: map[string]Claim{}}
		return tx.PutState(state)
	})
	if err != nil {
		return SessionView{}, err
	}
	return s.Session(ctx, caller, state.ID)
}

// Inventory records Runner discovery and returns the authorized selection. The
// full session directory stays on the Runner; only display fields cross the
// wire. replace is true for a Runner report, false for a Hub read.
func (s *Service) Inventory(ctx context.Context, caller Caller, device string, incoming []Listening, replace bool, expected ...Runtime) (Inventory, error) {
	out := Inventory{Candidates: []Listening{}, AutoListen: s.AutoListen}
	if caller.Principal == "" || (!caller.Admin && caller.DeviceID != device) {
		return out, ErrForbidden
	}
	err := s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		if replace {
			if len(expected) != 1 || caller.DeviceID != device {
				return ErrForbidden
			}
			rt, err := tx.Runtime(device)
			if err != nil || !runtimeEqual(rt, expected[0]) {
				return ErrFenced
			}
			if err = s.replaceListening(tx, caller, device, incoming); err != nil {
				return err
			}
		}
		all, err := tx.Listening(device)
		if err != nil {
			return err
		}
		for _, v := range all {
			if !visible(caller, v.RepoKey) {
				continue
			}
			if v.LineageID != "" {
				if state, e := tx.State(v.LineageID); e == nil {
					v.SyncedRecords = state.HistoryHead.Records
				} else if !errors.Is(e, ErrMissing) {
					return e
				}
			}
			out.Candidates = append(out.Candidates, v)
		}
		return nil
	})
	return out, err
}

func (s *Service) replaceListening(tx Transaction, caller Caller, device string, incoming []Listening) error {
	now := s.now().UTC()
	copies, err := tx.Copies()
	if err != nil {
		return err
	}
	old, err := tx.Listening(device)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, v := range incoming {
		if !validID(v.ID) || len(v.ID) > 128 || !sessionsNativeKey(v.NativeKey) || !visible(caller, v.RepoKey) {
			continue
		}
		if v.Agent == "" || (s.agents != nil && !s.agents.Supported(v.Agent)) {
			continue
		}
		seen[v.ID] = true
		row := Listening{ID: v.ID, DeviceID: device, NativeKey: v.NativeKey, RepoKey: v.RepoKey, Title: v.Title, Agent: v.Agent, CWD: v.CWD, Present: true, UpdatedAt: now}
		for _, previous := range old {
			if previous.ID != v.ID {
				continue
			}
			row.Selected, row.LineageID, row.CopyID = previous.Selected, previous.LineageID, previous.CopyID
			break
		}
		if v.CopyID != "" {
			row.CopyID = v.CopyID
		}
		for _, copy := range copies {
			if copy.DeviceID != device {
				continue
			}
			if copy.ID == v.ID || (row.CopyID != "" && copy.ID == row.CopyID) {
				if row.CopyID == "" {
					row.CopyID = copy.ID
				}
				if copy.LineageID != "" {
					row.LineageID = copy.LineageID
					state, e := tx.State(copy.LineageID)
					if e != nil {
						return e
					}
					for _, run := range state.Runs {
						if run.CopyID == copy.ID && (run.State == "running" || run.State == "starting" || run.State == "initializing") {
							row.Selected = true
						}
					}
				}
			}
		}
		if row.LineageID != "" {
			state, err := tx.State(row.LineageID)
			if err != nil {
				return err
			}
			if state.Title == "" {
				state.Title = v.Title
			}
			if state.Agent == "" {
				state.Agent = v.Agent
			}
			if bound := state.DeviceCopies[device]; bound != "" && bound != row.CopyID {
				row.Selected = false
			}
			if v.UpdatedAt.After(state.UpdatedAt) {
				state.UpdatedAt = v.UpdatedAt
			}
			if err = tx.PutState(state); err != nil {
				return err
			}
		}
		if err = tx.PutListening(row); err != nil {
			return err
		}
	}
	for _, previous := range old {
		if seen[previous.ID] || !previous.Present {
			continue
		}
		previous.Present = false
		previous.UpdatedAt = now
		if err = tx.PutListening(previous); err != nil {
			return err
		}
	}
	return nil
}

// SelectListening explicitly imports or stops listening to a discovered native
// session. Discovery alone never creates a lineage.
func (s *Service) SelectListening(ctx context.Context, caller Caller, device, id string, selected bool) (Listening, error) {
	var out Listening
	if !caller.Admin {
		return out, ErrForbidden
	}
	err := s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		rows, err := tx.Listening(device)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.ID == id {
				out = row
				break
			}
		}
		if out.ID == "" {
			return ErrMissing
		}
		if !visible(caller, out.RepoKey) {
			return ErrForbidden
		}
		if out.LineageID != "" {
			state, err := tx.State(out.LineageID)
			if err != nil {
				return err
			}
			if selected && state.DiscardedBranch() {
				return ErrConflict
			}
			if !selected && live(state) {
				return ErrConflict
			}
		}
		now := s.now().UTC()
		if selected && out.LineageID == "" {
			out.LineageID = "hub-" + newID()
			state := State{ID: out.LineageID, RepoKey: out.RepoKey, Title: out.Title, Agent: out.Agent, UpdatedAt: now, HistoryHead: EmptyHead(), Runs: map[string]Run{}, Checkpoints: map[string]Checkpoint{}, IssuedClaims: map[string]Claim{}}
			if err = tx.PutState(state); err != nil {
				return err
			}
		}
		if s.AutoListen {
			out.Selected = selected
		} else {
			out.Selected = false
			if selected && out.LineageID != "" {
				state, err := tx.State(out.LineageID)
				if err != nil {
					return err
				}
				if !state.ConnectOnly() {
					state.SyncRequest = &SyncRequest{ID: newID(), DeviceID: device, CandidateID: out.ID, CreatedAt: now}
					state.UpdatedAt = now
					if err = tx.PutState(state); err != nil {
						return err
					}
				}
			}
		}
		if selected && out.CopyID != "" {
			if copy, err := tx.Copy(out.CopyID); err == nil {
				copy.LineageID = out.LineageID
				if err = tx.PutCopy(copy); err != nil {
					return err
				}
			}
		}
		out.UpdatedAt = now
		return tx.PutListening(out)
	})
	return out, err
}

// RequestStart records an administrator start intent as a pending Run. The Run
// is the order: no parallel request record exists.
func (s *Service) RequestStart(ctx context.Context, caller Caller, lineageID, device, runID string, recovery bool, expectedRuntime ...string) (Run, error) {
	runtime := ""
	if len(expectedRuntime) > 0 {
		runtime = expectedRuntime[0]
	}
	// Legacy execution callers carry no workspace field. Resume the directory
	// already recorded for this device; a session with no recorded workspace
	// still has to name one through StartInWorkspace.
	path := ""
	_ = s.readTransaction(ctx, func(tx ReadTransaction) error {
		st, err := tx.State(lineageID)
		if err != nil {
			return err
		}
		path = st.DeviceWorkspaces[device]
		return nil
	})
	return s.StartInWorkspace(ctx, caller, lineageID, device, runID, recovery, runtime, path, false)
}

// StartInWorkspace optionally selects an existing directory on the target device.
type WorkspaceSelection struct {
	ID          string
	Mode        string
	SourceRunID string
}

func (s *Service) StartInWorkspace(ctx context.Context, caller Caller, lineageID, device, runID string, recovery bool, expectedRuntime, workspacePath string, createWorkspace bool, selections ...WorkspaceSelection) (Run, error) {
	var out Run
	selection := WorkspaceSelection{}
	if len(selections) > 0 {
		selection = selections[0]
	}
	if selection.Mode != "" && selection.Mode != "bound" && selection.Mode != "default" && selection.Mode != "worktree" && selection.Mode != "existing" {
		return out, ErrConflict
	}
	if (createWorkspace && workspacePath != "") || len(workspacePath) > 4096 || strings.ContainsAny(workspacePath, "\x00\r\n") {
		return out, ErrConflict
	}
	if !caller.Admin || !productID(runID) {
		return out, ErrForbidden
	}
	err := s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		catalog, err := migrateWorkspaceCatalog(tx, s.now().UTC())
		if err != nil {
			return err
		}
		state, err := tx.State(lineageID)
		if err != nil {
			return err
		}
		if state.HiddenBranch() {
			return ErrConflict
		}
		if !visible(caller, state.RepoKey) {
			return ErrForbidden
		}
		if err = Expire(tx, &state, s.now().UTC()); err != nil {
			return err
		}
		if old, ok := state.Runs[runID]; ok {
			if old.Runtime.DeviceID != device || old.RequestedWorkspacePath != workspacePath || old.WorkspaceMode != selection.Mode || old.SourceRunID != selection.SourceRunID || (selection.ID != "" && old.WorkspaceID != selection.ID) || old.CreateWorkspace != createWorkspace || old.RecoveryConfirmed != recovery || old.Origin != "hub" {
				return ErrConflict
			}
			out = old
			return tx.PutState(state)
		}
		if live(state) || state.Reservation != nil {
			return ErrConflict
		}
		for _, run := range state.Runs {
			if run.AbortIntegration == "pending" {
				return ErrConflict
			}
			if run.State == "stop_unknown" && !recovery {
				return ErrRecoveryConfirmation
			}
			if run.State == "stop_unknown" && !s.allowRecovery(state.RepoKey) {
				return ErrForbidden
			}
			if run.State == "pending" {
				return ErrConflict
			}
		}
		rt, err := tx.Runtime(device)
		if err != nil || rt.ID == "" {
			return ErrFenced
		}
		if expectedRuntime != "" && rt.ID != expectedRuntime {
			return ErrFenced
		}
		now := s.now().UTC()
		if createWorkspace {
			// Workspace creation is an explicit directory choice now; the Hub
			// never asks a Runner to invent a managed directory on start.
			return ErrWorkspaceRequired
		}
		requestedPath := workspacePath
		workspaceID := selection.ID
		if selection.SourceRunID != "" {
			prior, ok := state.Runs[selection.SourceRunID]
			if !ok || prior.Runtime.DeviceID != device || (prior.State != "stopped" && prior.State != "not_started") || selection.Mode != "worktree" {
				return ErrConflict
			}
			// Switch from the actual workspace used by that attempt even when
			// the project's default has changed in the meantime.
			if prior.Worktree != nil {
				workspacePath = prior.Worktree.Path
			} else {
				workspacePath = prior.WorkspacePath
			}
			workspaceID = prior.WorkspaceID
			if workspacePath == "" && workspaceID == "" {
				return ErrWorkspaceRequired
			}
			w, _, err := ensureProjectWorkspace(&catalog, state.ProjectID, device, workspacePath, now)
			if err != nil {
				return err
			}
			workspaceID, workspacePath = w.ID, w.Path
		} else {
			if workspaceID == "" && workspacePath == "" && recovery {
				// Recovery is an explicit confirmation of the recorded directory;
				// a normal start must still name its workspace.
				workspacePath = state.DeviceWorkspaces[device]
			}
			if workspaceID == "" && workspacePath == "" {
				return ErrWorkspaceRequired
			}
			w, project, err := resolveStartWorkspace(&catalog, device, workspaceID, workspacePath, state.ProjectID, now)
			if err != nil {
				return err
			}
			workspaceID, workspacePath = w.ID, w.Path
			if state.ProjectID != project.ID {
				state.ProjectID = project.ID
				for d, id := range state.WorkspaceBindings {
					if other, ok := catalog.Workspaces[id]; !ok || other.ProjectID != project.ID {
						delete(state.WorkspaceBindings, d)
					}
				}
				for d, p := range state.DeviceWorkspaces {
					if other, ok := workspaceByPath(catalog, d, p); !ok || other.ProjectID != project.ID {
						delete(state.DeviceWorkspaces, d)
					}
				}
			}
		}
		if err := tx.PutWorkspaceCatalog(catalog); err != nil {
			return err
		}
		if selection.Mode == "worktree" && state.Checkpoints[state.RestorableCheckpoint].Workspace == nil {
			return ErrCheckpointUnverified
		}
		out = Run{RequestedWorkspacePath: requestedPath, WorkspaceID: workspaceID, WorkspaceMode: selection.Mode, SourceRunID: selection.SourceRunID, CreateWorkspace: createWorkspace, WorkspacePath: workspacePath, ID: runID, Runtime: rt, State: "pending", Origin: "hub", SessionAcquired: "unknown", RecoveryConfirmed: recovery}
		if state.Checkpoints[state.RestorableCheckpoint].Workspace != nil {
			out.RestoreCheckpointID = state.RestorableCheckpoint
		}
		if selection.SourceRunID != "" {
			prior := state.Runs[selection.SourceRunID]
			out.CodeCheckpointID = prior.RestoreCheckpointID
			if prior.CodeCheckpointID != "" {
				out.CodeCheckpointID = prior.CodeCheckpointID
			}
			if cp := state.Checkpoints[out.CodeCheckpointID]; cp.Workspace == nil || !CanAttemptRestore(cp) {
				return ErrCheckpointUnverified
			}
		}
		state.Runs[runID] = out
		state.CurrentRun = runID
		state.UpdatedAt = now
		return tx.PutState(state)
	})
	return out, err
}

// StopSession requests a managed stop. Pending, unstarted intents are cancelled
// without inventing process evidence.
func (s *Service) StopSession(ctx context.Context, caller Caller, id string) error {
	if !caller.Admin {
		return ErrForbidden
	}
	return s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		state, err := tx.State(id)
		if err != nil {
			return err
		}
		run, ok := state.Runs[state.CurrentRun]
		if !ok {
			return ErrMissing
		}
		switch run.State {
		case "running", "starting", "initializing":
			run.State = "stopping"
			state.Runs[run.ID] = run
			state.InputHolder = ""
			state.InputVersion++
		case "pending":
			run.State = "not_started"
			if run.Origin == "hub" {
				run.AbortIntegration = "pending"
				run.AbortAttempt++
			}
			run.SessionAcquired = "never"
			run.Failure = &StartFailure{Reason: "cancelled", ProcessState: "not_created", SessionAcquired: "never", Message: "启动请求已取消"}
			state.Runs[run.ID] = run
			if state.Reservation != nil && state.Reservation.RunID == run.ID {
				state.Reservation = nil
			}
		}
		state.UpdatedAt = s.now().UTC()
		return tx.PutState(state)
	})
}

// RequestCheckpoint asks the Runner that currently uploads this lineage to
// freeze a native checkpoint. It records intent only; capture, upload and
// checkpoint.put remain the Runner's responsibility under its lease.
func (s *Service) RequestCheckpoint(ctx context.Context, caller Caller, id, requestID, deviceID string) (CheckpointRequest, error) {
	var out CheckpointRequest
	if !caller.Admin || !validID(requestID) {
		return out, ErrForbidden
	}
	err := s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		state, err := tx.State(id)
		if err != nil {
			return err
		}
		if !visible(caller, state.RepoKey) {
			return ErrForbidden
		}
		now := s.now().UTC()
		if err = Expire(tx, &state, now); err != nil {
			return err
		}
		// A connect-only lineage never freezes a native package, so there is no
		// cloud checkpoint to request. It is a terminal answer, not a retryable
		// conflict: the operator must change the session policy first.
		if state.ConnectOnly() {
			return ErrTransportPolicy
		}
		if old := state.CheckpointRequest; old != nil {
			if old.ID == requestID {
				out = *old
				return tx.PutState(state)
			}
			if old.Stage != "FAILED" && now.Before(old.CreatedAt.Add(checkpointRequestDuration)) {
				return ErrConflict
			}
		}
		out = CheckpointRequest{ID: requestID, CreatedAt: now}
		if deviceID != "" {
			// The guided Git-init flow names the Runner that holds the workspace
			// files; a checkpoint freezes that device's copy when it has one.
			// A picker target without a copy is only a hint: fall back to the
			// lease/copy authority instead of turning a normal save into a
			// conflict.
			copies, err := tx.Copies()
			if err != nil {
				return err
			}
			for _, c := range copies {
				if c.LineageID == state.ID && c.DeviceID == deviceID {
					out.DeviceID = deviceID
					break
				}
			}
		}
		if out.DeviceID == "" && state.Lease != nil {
			out.DeviceID = state.Lease.Runtime.DeviceID
		}
		if out.DeviceID == "" {
			copies, err := tx.Copies()
			if err != nil {
				return err
			}
			for _, c := range copies {
				if c.LineageID == state.ID {
					out.DeviceID = c.DeviceID
					break
				}
			}
			if out.DeviceID == "" {
				// No native copy has been registered, so no Runner can freeze a
				// package for this lineage yet.
				return ErrConflict
			}
		}
		// A user-selected directory is not uploaded silently. Managed
		// workspaces are AgentRepo-owned and need no consent; anything else is
		// gated until GrantSnapshotConsent records the operator's approval.
		if out.DeviceID != "" {
			path := state.DeviceWorkspaces[out.DeviceID]
			catalog, catalogErr := tx.WorkspaceCatalog()
			if catalogErr != nil {
				return catalogErr
			}
			for _, w := range catalog.Workspaces {
				if w.DeviceID != out.DeviceID || w.Kind != "directory" || w.Managed ||
					pathidentity.Workspace(w.Path) != pathidentity.Workspace(path) {
					continue
				}
				if !state.SnapshotConsent[snapshotConsentKey(out.DeviceID, path)] {
					return ErrSnapshotConsent
				}
				break
			}
		}
		state.CheckpointRequest = &out
		return tx.PutState(state)
	})
	return out, err
}

func snapshotConsentKey(device, path string) string {
	return device + "\x00" + pathidentity.Workspace(path)
}

// GrantSnapshotConsent records an explicit approval for one session, device and
// directory. It is scoped to that pair; a different path or device asks again.
func (s *Service) GrantSnapshotConsent(ctx context.Context, caller Caller, id, deviceID, path string) error {
	if !caller.Admin || deviceID == "" || path == "" {
		return ErrForbidden
	}
	return s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		state, err := tx.State(id)
		if err != nil {
			return err
		}
		if !visible(caller, state.RepoKey) {
			return ErrForbidden
		}
		catalog, err := tx.WorkspaceCatalog()
		if err != nil {
			return err
		}
		found := false
		for _, w := range catalog.Workspaces {
			if w.DeviceID == deviceID && w.Kind == "directory" &&
				pathidentity.Workspace(w.Path) == pathidentity.Workspace(path) {
				found = true
				break
			}
		}
		if !found {
			return ErrConflict
		}
		if state.SnapshotConsent == nil {
			state.SnapshotConsent = map[string]bool{}
		}
		state.SnapshotConsent[snapshotConsentKey(deviceID, path)] = true
		state.UpdatedAt = s.now().UTC()
		return tx.PutState(state)
	})
}

// RequestSync records an explicit one-shot sync request on a lineage so the
// owning Runner uploads the latest local transcript on demand.
func (s *Service) RequestSync(ctx context.Context, caller Caller, id, requestID string) (SyncRequest, error) {
	var out SyncRequest
	if !caller.Admin || !validID(requestID) {
		return out, ErrForbidden
	}
	err := s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		state, err := tx.State(id)
		if err != nil {
			return err
		}
		if !visible(caller, state.RepoKey) {
			return ErrForbidden
		}
		if state.DiscardedBranch() {
			return ErrConflict
		}
		now := s.now().UTC()
		if err = Expire(tx, &state, now); err != nil {
			return err
		}
		if state.ConnectOnly() {
			return ErrTransportPolicy
		}
		if old := state.SyncRequest; old != nil {
			if old.ID == requestID {
				out = *old
				return tx.PutState(state)
			}
			if old.Stage != "FAILED" && now.Before(old.CreatedAt.Add(checkpointRequestDuration)) {
				return ErrConflict
			}
		}
		out = SyncRequest{ID: requestID, CreatedAt: now}
		if state.Lease != nil {
			out.DeviceID = state.Lease.Runtime.DeviceID
		} else {
			if state.MaintenanceDeviceID != "" {
				out.DeviceID = state.MaintenanceDeviceID
			}
			if out.DeviceID == "" {
				copies, err := tx.Copies()
				if err != nil {
					return err
				}
				for _, c := range copies {
					if c.LineageID == state.ID {
						out.DeviceID = c.DeviceID
						break
					}
				}
			}
			if out.DeviceID == "" {
				rows, err := tx.Listening("")
				if err != nil {
					return err
				}
				for _, row := range rows {
					if row.LineageID == state.ID {
						out.DeviceID = row.DeviceID
						out.CandidateID = row.ID
						break
					}
				}
			}
			if out.DeviceID == "" {
				return ErrConflict
			}
		}
		state.SyncRequest = &out
		return tx.PutState(state)
	})
	return out, err
}

// DeleteSession removes a logical session and the Hub data owned by it. Native
// files on a Runner are outside this boundary; the discovery row is unlinked so
// the same native session can be imported again. A live, pending, unknown or
// parent lineage is refused rather than cascaded.
func (s *Service) DeleteSession(ctx context.Context, caller Caller, id string) error {
	if !caller.Admin {
		return ErrForbidden
	}
	var summaryDigests []string
	err := s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		state, err := tx.State(id)
		if err != nil {
			return err
		}
		if state.HiddenBranch() {
			return ErrConflict
		}
		if !visible(caller, state.RepoKey) {
			return ErrForbidden
		}
		if err = Expire(tx, &state, s.now().UTC()); err != nil {
			return err
		}
		blocked := live(state) || state.Reservation != nil || state.Lease != nil
		for _, run := range state.Runs {
			if run.State == "pending" || run.State == "stop_unknown" || (run.Worktree != nil && run.Worktree.Status != "removed") {
				blocked = true
			}
		}
		if !blocked {
			states, err := tx.States()
			if err != nil {
				return err
			}
			for _, other := range states {
				if other.DiscardedBranch() || other.Parent == nil || other.Parent.LineageID != id {
					continue
				}
				// A handoff target is not a checkpoint branch: its parent names
				// the source for provenance only, and the target stays fully
				// usable after the source is deleted. Only a fork child blocks.
				if other.Parent.Kind == ParentKindHandoff {
					continue
				}
				blocked = true
				break
			}
		}
		if blocked {
			if err = tx.PutState(state); err != nil {
				return err
			}
			return ErrConflict
		}
		// Capture the summaries the cascade is about to orphan while the rows
		// are still visible in this write transaction.
		if collector, ok := tx.(handoffSummaryCollector); ok {
			summaryDigests, err = collector.HandoffSummaryDigests(id)
			if err != nil {
				return err
			}
		}
		if err = tx.DeleteState(id); err != nil {
			return err
		}
		// Deleting the last session of a Hub-created project leaves an
		// unreachable catalog row behind. Prune it in the same transaction so a
		// deleted session never keeps showing as an empty project.
		catalog, err := tx.WorkspaceCatalog()
		if err != nil {
			return err
		}
		remaining, err := tx.States()
		if err != nil {
			return err
		}
		referenced := make(map[string]bool, len(remaining))
		for _, st := range remaining {
			if st.ProjectID != "" {
				referenced[st.ProjectID] = true
			}
		}
		if pruneOrphanProjects(&catalog, referenced) {
			return tx.PutWorkspaceCatalog(catalog)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if s.summaryCleanup != nil && len(summaryDigests) > 0 {
		return s.summaryCleanup(ctx, summaryDigests)
	}
	return nil
}

// handoffSummaryCollector is implemented by the storage transaction. It is an
// optional interface so test doubles do not need to understand handoffs.
type handoffSummaryCollector interface {
	HandoffSummaryDigests(lineageID string) ([]string, error)
}

// ApprovedRecovery proves an exact administrator-created start intent. It never
// turns an arbitrary request into recovery authority.
func (s *Service) ApprovedRecovery(ctx context.Context, caller Caller, q Request) bool {
	approved := false
	_ = s.readTransaction(ctx, func(tx ReadTransaction) error {
		state, err := tx.State(q.LineageID)
		if err != nil {
			return err
		}
		run, ok := state.Runs[q.RunID]
		approved = ok && run.State == "pending" && run.RecoveryConfirmed && run.Runtime == q.Runtime && caller.DeviceID == run.Runtime.DeviceID
		return nil
	})
	return approved
}

func (s *Service) ForkSession(ctx context.Context, caller Caller, parent, id, checkpointID string) (SessionView, error) {
	if !caller.Admin || !productID(id) {
		return SessionView{}, ErrForbidden
	}
	var child State
	err := s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		state, err := tx.State(parent)
		if err != nil {
			return err
		}
		if state.HiddenBranch() {
			return ErrConflict
		}
		// A fork is a cloud-side branch of a checkpoint that a connect-only
		// lineage never uploaded; it must be refused before any child row exists.
		if state.ConnectOnly() {
			return ErrTransportPolicy
		}
		if old, e := tx.State(id); e == nil {
			if old.Parent == nil || old.Parent.LineageID != parent || (checkpointID != "" && old.Parent.CheckpointID != checkpointID) {
				return ErrConflict
			}
			child = old
			return nil
		} else if !errors.Is(e, ErrMissing) {
			return e
		}
		var cp Checkpoint
		for _, v := range state.Checkpoints {
			// A fork starts from an attempt-level checkpoint. The parent's accepted proof is never copied
			// to the child, and the child's restore re-verifies the package and target.
			if (checkpointID != "" && v.ID != checkpointID) || !CanAttemptRestore(v) {
				continue
			}
			if cp.ID == "" || betterBranchCheckpoint(v, cp) {
				cp = v
			}
		}
		if cp.Workspace != nil {
			for _, run := range state.Runs {
				if run.State == "stop_unknown" {
					return ErrConflict
				}
			}
		}
		if cp.ID == "" || !CanAttemptRestore(cp) {
			return ErrCheckpointLag
		}
		copy, err := tx.Copy(cp.Claim.CopyID)
		if err != nil {
			return err
		}
		title, agent := sessionMetadata(state, s.agents)
		now := s.now().UTC()
		// The child starts with no proof context and no derived recovery hint. Its Recoverable
		// stays false until a fresh challenge authorizes this lineage. Copying the parent's
		// acceptance would turn an artifact copy into execution authority.
		child = State{ID: id, RepoKey: state.RepoKey, Title: title + "（分支）", Agent: agent, UpdatedAt: now, HistoryHead: cp.CoversThrough, Runs: map[string]Run{}, Checkpoints: map[string]Checkpoint{cp.ID: cp}, IssuedClaims: map[string]Claim{}, Parent: &Parent{Kind: ParentKindFork, LineageID: parent, CheckpointID: cp.ID, Head: cp.CoversThrough}, HistoryGap: cp.CoversThrough != state.HistoryHead}
		if err = tx.PutState(child); err != nil {
			return err
		}
		if err = tx.ForkHistory(parent, id, cp.CoversThrough); err != nil {
			return err
		}
		return tx.Pin(child, copy, cp)
	})
	if err != nil {
		return SessionView{}, err
	}
	return s.Session(ctx, caller, child.ID)
}

// ImportLegacy links one already-discovered native session to an explicit old
// start key. It is enrollment, never discovery by side effect.
func (s *Service) ImportLegacy(ctx context.Context, caller Caller, device, native, id string) error {
	if !caller.Admin || !productID(id) {
		return ErrForbidden
	}
	return s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		rows, err := tx.Listening(device)
		if err != nil {
			return err
		}
		var match Listening
		count := 0
		for _, row := range rows {
			if row.NativeKey == native && row.Present {
				match = row
				count++
			}
		}
		if count != 1 {
			return ErrConflict
		}
		if match.LineageID != "" && match.LineageID != id {
			return ErrConflict
		}
		state, err := tx.State(id)
		if errors.Is(err, ErrMissing) {
			state = State{ID: id, RepoKey: match.RepoKey, Title: match.Title, Agent: match.Agent, UpdatedAt: s.now().UTC(), HistoryHead: EmptyHead(), Runs: map[string]Run{}, Checkpoints: map[string]Checkpoint{}, IssuedClaims: map[string]Claim{}}
			if err = tx.PutState(state); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		match.LineageID = id
		match.Selected = true
		match.UpdatedAt = s.now().UTC()
		return tx.PutListening(match)
	})
}

// workspaceFor reuses the Runner's discovery row for display metadata. The
// stored CWD already identifies the imported session's workspace, so the
// lineage does not persist a second copy of the device and path. Forked
// sessions fall back to their parent's workspace.
func workspaceFor(state State, rows []Listening) *sessions.RepoWorkspace {
	ids := []string{state.ID}
	if state.Parent != nil {
		ids = append(ids, state.Parent.LineageID)
	}
	for _, id := range ids {
		for i := range rows {
			row := &rows[i]
			if row.LineageID != id || row.CWD == "" {
				continue
			}
			return &sessions.RepoWorkspace{
				DeviceID:  row.DeviceID,
				CWD:       row.CWD,
				Project:   sessions.ProjectFromCWD(row.CWD),
				RepoKey:   row.RepoKey,
				RepoName:  sessions.LocalRepoName(row.CWD),
				LocalOnly: strings.HasPrefix(row.RepoKey, "local:"),
				IsGit:     strings.HasPrefix(row.RepoKey, "git:"),
				UpdatedAt: row.UpdatedAt,
			}
		}
	}
	return nil
}

// Older automatic forks omitted product metadata. Recover it from ancestry
// before applying display defaults, and let the caller persist the repair.
func inheritForkMetadata(tx ReadTransaction, state *State) error {
	parent := state.Parent
	seen := map[string]bool{state.ID: true}
	for parent != nil && (state.Agent == "" || state.Title == "") {
		if seen[parent.LineageID] {
			break
		}
		seen[parent.LineageID] = true
		source, err := tx.State(parent.LineageID)
		if errors.Is(err, ErrMissing) {
			break
		}
		if err != nil {
			return err
		}
		if state.Agent == "" {
			state.Agent = source.Agent
		}
		if state.Title == "" && source.Title != "" {
			state.Title = source.Title + "（分支）"
		}
		parent = source.Parent
	}
	return nil
}

func sessionMetadata(state State, agents AgentLookup) (title, agent string) {
	title, agent = state.Title, state.Agent
	if title == "" {
		title = state.ID
	}
	if agent == "" && agents != nil {
		agent = agents.InferAgent(state.ID)
	}
	return title, agent
}

func productID(id string) bool {
	if len(id) < 1 || len(id) > 128 {
		return false
	}
	for _, v := range id {
		if !(v >= 'a' && v <= 'z' || v >= 'A' && v <= 'Z' || v >= '0' && v <= '9' || v == '-' || v == '_') {
			return false
		}
	}
	return true
}

func visible(c Caller, repo string) bool {
	if c.Principal == "" {
		return false
	}
	if c.Admin {
		return true
	}
	for _, grant := range c.Repos {
		if grant == "*" || grant == repo {
			return true
		}
	}
	return false
}

func live(s State) bool {
	for _, r := range s.Runs {
		switch r.State {
		case "running", "starting", "initializing", "stopping":
			return true
		}
	}
	return false
}

func sessionsNativeKey(key string) bool {
	return key != "" && !strings.HasPrefix(key, "device:") && len(key) <= 256
}
