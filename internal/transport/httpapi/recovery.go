package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"agentrepo/internal/sessions/lineage"
)

// recoveryBodyLimit bounds every recovery request body. The reader is wrapped before the decoder
// allocates anything, so an oversized body is refused without being read into memory.
const recoveryBodyLimit = 64 << 10

// maxRecoveryTTLSeconds is the longest challenge lifetime a client may ask for. Zero asks for the
// core default.
const maxRecoveryTTLSeconds = 3600

// Fixed error codes. A response never echoes a path, a field value or a core error message.
const (
	recoveryCodeInvalid     = "recovery_invalid"
	recoveryCodeForbidden   = "recovery_forbidden"
	recoveryCodeNotFound    = "recovery_not_found"
	recoveryCodeConflict    = "recovery_conflict"
	recoveryCodeFenced      = "recovery_fenced"
	recoveryCodeLag         = "recovery_checkpoint_lag"
	recoveryCodeTooLarge    = "recovery_request_too_large"
	recoveryCodeUnavailable = "verification_unavailable"
	recoveryCodeInternal    = "recovery_internal_error"
)

// The wire types below are decoded with DisallowUnknownFields. A field the client may not set,
// such as a caller, a server timestamp, a nonce, a marker or an accepted flag, is an unknown field
// and fails the request. Caller identity always comes from protocolCaller, never from a body.

// recoveryKeyBody omits CreatedAt and RevokedAt, which the core owns.
type recoveryKeyBody struct {
	ID              string   `json:"id"`
	VerifierID      string   `json:"verifierId"`
	PublicKey       []byte   `json:"publicKey"`
	RepoKeys        []string `json:"repoKeys"`
	TargetDeviceIDs []string `json:"targetDeviceIds"`
}

// recoveryProfileBody omits CreatedAt and RevokedAt, which the core owns.
type recoveryProfileBody struct {
	ID                    string   `json:"id"`
	Version               string   `json:"version"`
	RulesVersion          string   `json:"rulesVersion"`
	Agent                 string   `json:"agent"`
	AgentVersion          string   `json:"agentVersion"`
	AgentBinarySHA256     string   `json:"agentBinarySha256"`
	TargetOS              string   `json:"targetOs"`
	SessionScope          string   `json:"sessionScope"`
	SourceAdapterVersions []string `json:"sourceAdapterVersions"`
	Enabled               bool     `json:"enabled"`
}

// recoveryReasonBody carries the audit reason for every revocation.
type recoveryReasonBody struct {
	Reason string `json:"reason"`
}

// recoveryChallengeBody is the client's request for one challenge. It has no nonce, user marker,
// task ID or verifier field. The core chooses those.
type recoveryChallengeBody struct {
	LineageID      string                `json:"lineageId"`
	CheckpointID   string                `json:"checkpointId"`
	KeyID          string                `json:"keyId"`
	ProfileID      string                `json:"profileId"`
	ProfileVersion string                `json:"profileVersion"`
	Target         lineage.TargetRuntime `json:"target"`
	TargetCut      lineage.NativeCut     `json:"targetCut"`
	TTLSeconds     int64                 `json:"ttlSeconds"`
}

// decodeRecoveryJSON reads exactly one strict JSON value from a body of at most recoveryBodyLimit
// bytes. It rejects unknown fields, trailing data and oversized bodies with a fixed error.
func decodeRecoveryJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.ContentLength > recoveryBodyLimit {
		fail(w, http.StatusRequestEntityTooLarge, recoveryCodeTooLarge)
		return false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, recoveryBodyLimit))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		failRecoveryDecode(w, err)
		return false
	}
	// A second value, even an empty one, is trailing data. Only io.EOF means the body ended.
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		failRecoveryDecode(w, err)
		return false
	}
	return true
}

func failRecoveryDecode(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		fail(w, http.StatusRequestEntityTooLarge, recoveryCodeTooLarge)
		return
	}
	fail(w, http.StatusBadRequest, recoveryCodeInvalid)
}

// recoveryTTL converts the client's ttlSeconds into a duration. The range is checked before the
// multiplication, so the conversion cannot overflow.
func recoveryTTL(seconds int64) (time.Duration, bool) {
	if seconds < 0 || seconds > maxRecoveryTTLSeconds {
		return 0, false
	}
	return time.Duration(seconds) * time.Second, true
}

// recoveryError maps a core error to a fixed status and code. The original text is never sent,
// because it can name a path, a field or a stored value.
func recoveryError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, lineage.ErrForbidden):
		fail(w, http.StatusForbidden, recoveryCodeForbidden)
	case errors.Is(err, lineage.ErrMissing):
		fail(w, http.StatusNotFound, recoveryCodeNotFound)
	case errors.Is(err, lineage.ErrFenced):
		fail(w, http.StatusConflict, recoveryCodeFenced)
	case errors.Is(err, lineage.ErrCheckpointLag):
		fail(w, http.StatusConflict, recoveryCodeLag)
	case errors.Is(err, lineage.ErrConflict):
		fail(w, http.StatusConflict, recoveryCodeConflict)
	case errors.Is(err, lineage.ErrUnsupported):
		// Issue and submit answer here while the service is disabled.
		fail(w, http.StatusServiceUnavailable, recoveryCodeUnavailable)
	case recoveryInvalid(err):
		fail(w, http.StatusBadRequest, recoveryCodeInvalid)
	default:
		fail(w, http.StatusInternalServerError, recoveryCodeInternal)
	}
}

// recoveryInvalid reports a validation failure from the evidence structures or the attestation
// checks.
func recoveryInvalid(err error) bool {
	for _, target := range []error{
		lineage.ErrRecoveryInvalid,
		lineage.ErrAttestationChallenge,
		lineage.ErrAttestationReport,
		lineage.ErrAttestationKey,
		lineage.ErrAttestationVersion,
		lineage.ErrAttestationOutcome,
		lineage.ErrAttestationMismatch,
		lineage.ErrAttestationWindow,
		lineage.ErrAttestationSignature,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// recoveryReady answers 404 when no recovery service is configured, the same as an unknown path.
func (s *Server) recoveryReady(w http.ResponseWriter) bool {
	if s.Recovery == nil {
		fail(w, http.StatusNotFound, "接口不存在")
		return false
	}
	return true
}

func (s *Server) recoveryListKeys(w http.ResponseWriter, r *http.Request) {
	if !s.recoveryReady(w) {
		return
	}
	keys, err := s.Recovery.TrustKeys(r.Context(), protocolCaller(r))
	if err != nil {
		recoveryError(w, err)
		return
	}
	if keys == nil {
		keys = []lineage.RecoveryTrustKey{}
	}
	response(w, map[string]any{"keys": keys})
}

func (s *Server) recoveryRegisterKey(w http.ResponseWriter, r *http.Request) {
	if !s.recoveryReady(w) {
		return
	}
	var body recoveryKeyBody
	if !decodeRecoveryJSON(w, r, &body) {
		return
	}
	key, err := s.Recovery.RegisterTrustKey(r.Context(), protocolCaller(r), lineage.RecoveryTrustKey{
		ID:              body.ID,
		VerifierID:      body.VerifierID,
		PublicKey:       body.PublicKey,
		RepoKeys:        body.RepoKeys,
		TargetDeviceIDs: body.TargetDeviceIDs,
	})
	if err != nil {
		recoveryError(w, err)
		return
	}
	response(w, key)
}

func (s *Server) recoveryRevokeKey(w http.ResponseWriter, r *http.Request) {
	if !s.recoveryReady(w) {
		return
	}
	var body recoveryReasonBody
	if !decodeRecoveryJSON(w, r, &body) {
		return
	}
	if err := s.Recovery.RevokeTrustKey(r.Context(), protocolCaller(r), r.PathValue("id"), body.Reason); err != nil {
		recoveryError(w, err)
		return
	}
	response(w, map[string]string{"status": "revoked"})
}

func (s *Server) recoveryListProfiles(w http.ResponseWriter, r *http.Request) {
	if !s.recoveryReady(w) {
		return
	}
	profiles, err := s.Recovery.Profiles(r.Context(), protocolCaller(r))
	if err != nil {
		recoveryError(w, err)
		return
	}
	if profiles == nil {
		profiles = []lineage.RecoveryProfile{}
	}
	response(w, map[string]any{"profiles": profiles})
}

func (s *Server) recoveryRegisterProfile(w http.ResponseWriter, r *http.Request) {
	if !s.recoveryReady(w) {
		return
	}
	var body recoveryProfileBody
	if !decodeRecoveryJSON(w, r, &body) {
		return
	}
	profile, err := s.Recovery.RegisterProfile(r.Context(), protocolCaller(r), lineage.RecoveryProfile{
		ID:                    body.ID,
		Version:               body.Version,
		RulesVersion:          body.RulesVersion,
		Agent:                 body.Agent,
		AgentVersion:          body.AgentVersion,
		AgentBinarySHA256:     body.AgentBinarySHA256,
		TargetOS:              body.TargetOS,
		SessionScope:          body.SessionScope,
		SourceAdapterVersions: body.SourceAdapterVersions,
		Enabled:               body.Enabled,
	})
	if err != nil {
		recoveryError(w, err)
		return
	}
	response(w, profile)
}

func (s *Server) recoveryRevokeProfile(w http.ResponseWriter, r *http.Request) {
	if !s.recoveryReady(w) {
		return
	}
	var body recoveryReasonBody
	if !decodeRecoveryJSON(w, r, &body) {
		return
	}
	err := s.Recovery.RevokeProfile(r.Context(), protocolCaller(r), r.PathValue("id"), r.PathValue("version"), body.Reason)
	if err != nil {
		recoveryError(w, err)
		return
	}
	response(w, map[string]string{"status": "revoked"})
}

func (s *Server) recoveryRevokeAcceptance(w http.ResponseWriter, r *http.Request) {
	if !s.recoveryReady(w) {
		return
	}
	var body recoveryReasonBody
	if !decodeRecoveryJSON(w, r, &body) {
		return
	}
	if err := s.Recovery.RevokeAcceptance(r.Context(), protocolCaller(r), r.PathValue("id"), body.Reason); err != nil {
		recoveryError(w, err)
		return
	}
	response(w, map[string]string{"status": "revoked"})
}

func (s *Server) recoveryIssueChallenge(w http.ResponseWriter, r *http.Request) {
	if !s.recoveryReady(w) {
		return
	}
	var body recoveryChallengeBody
	if !decodeRecoveryJSON(w, r, &body) {
		return
	}
	ttl, ok := recoveryTTL(body.TTLSeconds)
	if !ok {
		fail(w, http.StatusBadRequest, recoveryCodeInvalid)
		return
	}
	task, err := s.Recovery.IssueChallenge(r.Context(), protocolCaller(r), lineage.RecoveryIssueRequest{
		LineageID:      body.LineageID,
		CheckpointID:   body.CheckpointID,
		KeyID:          body.KeyID,
		ProfileID:      body.ProfileID,
		ProfileVersion: body.ProfileVersion,
		Target:         body.Target,
		TargetCut:      body.TargetCut,
		TTL:            ttl,
	})
	if err != nil {
		recoveryError(w, err)
		return
	}
	response(w, task)
}

// recoverySubmitAttestation accepts the verifier's signed report. The path task must match the
// task the report answers, so a report cannot be filed under another task's URL.
func (s *Server) recoverySubmitAttestation(w http.ResponseWriter, r *http.Request) {
	if !s.recoveryReady(w) {
		return
	}
	var att lineage.RecoveryAttestation
	if !decodeRecoveryJSON(w, r, &att) {
		return
	}
	taskID := r.PathValue("id")
	if taskID == "" || att.Report.Challenge.TaskID != taskID {
		fail(w, http.StatusBadRequest, recoveryCodeInvalid)
		return
	}
	task, err := s.Recovery.SubmitAttestation(r.Context(), protocolCaller(r), att)
	if err != nil {
		recoveryError(w, err)
		return
	}
	response(w, task)
}

func (s *Server) recoveryListTasks(w http.ResponseWriter, r *http.Request) {
	if !s.recoveryReady(w) {
		return
	}
	lineageID := r.URL.Query().Get("lineageId")
	if lineageID == "" {
		fail(w, http.StatusBadRequest, recoveryCodeInvalid)
		return
	}
	tasks, err := s.Recovery.Tasks(r.Context(), protocolCaller(r), lineageID)
	if err != nil {
		recoveryError(w, err)
		return
	}
	if tasks == nil {
		tasks = []lineage.RecoveryTask{}
	}
	response(w, map[string]any{"tasks": tasks})
}

func (s *Server) recoveryTask(w http.ResponseWriter, r *http.Request) {
	if !s.recoveryReady(w) {
		return
	}
	task, err := s.Recovery.Task(r.Context(), protocolCaller(r), r.PathValue("id"))
	if err != nil {
		recoveryError(w, err)
		return
	}
	response(w, task)
}
