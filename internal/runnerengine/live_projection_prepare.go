package runnerengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"agentrepo/internal/platform/fileidentity"
	"agentrepo/internal/platform/safefs"
	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

type projectionPreparation struct {
	Batch  livesync.ProjectionBatch
	Proofs map[int64]livesync.PrefixProof
}

// Projection state is scalar and is copied at admission. Size/mtime in the job
// key invalidate work only; no job is accepted without strict byte hashing.
func (l *LiveSync) projectionPreparation(ctx context.Context, adapter sessions.TranscriptAdapter, item sessions.Session, state livesync.ProjectionState, size int64, claim lineage.Claim) (projectionPreparation, error) {
	info, err := os.Stat(item.File)
	if err != nil {
		return projectionPreparation{}, err
	}
	raw, _ := json.Marshal(struct {
		State          livesync.ProjectionState
		Claim          lineage.Claim
		Path, Agent    string
		Size, Modified int64
	}{state, claim, item.File, item.Agent, size, info.ModTime().UnixNano()})
	sum := sha256.Sum256(raw)
	value, err := l.prepare(ctx, "projection/"+state.SourceKey, hex.EncodeToString(sum[:]), func(job context.Context) (any, error) { return l.planProjectionData(job, adapter, item, state, size) })
	if err != nil {
		return projectionPreparation{}, err
	}
	prepared, ok := value.(projectionPreparation)
	if !ok {
		return projectionPreparation{}, errors.New("invalid projection preparation result")
	}
	return prepared, nil
}

// planProjectionData proves the acknowledged prefix once and continues that
// exact SHA state through the SAME bytes fed to the projection parser. Record
// boundary proofs let request fitting pick a smaller cut without re-reading an
// 8 GiB prefix. It does no network/cursor writes or mutable track access.
func (l *LiveSync) planProjectionData(ctx context.Context, adapter sessions.TranscriptAdapter, item sessions.Session, state livesync.ProjectionState, size int64) (projectionPreparation, error) {
	if err := ctx.Err(); err != nil {
		return projectionPreparation{}, err
	}
	if adapter == nil {
		return projectionPreparation{}, errors.New("projection adapter unavailable")
	}
	f, err := os.Open(item.File)
	if err != nil {
		return projectionPreparation{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return projectionPreparation{}, err
	}
	if !info.Mode().IsRegular() {
		return projectionPreparation{}, errors.New("projection source is not regular")
	}
	if info.Size() > liveNativeSourceMaxBytes {
		return projectionPreparation{}, livesync.ErrPrefixTooLarge
	}
	if size != info.Size() {
		return projectionPreparation{}, errSourceChanged
	}
	var head [16]byte
	if n := min(int64(len(head)), size); n > 0 {
		read, err := f.ReadAt(head[:n], 0)
		if err != nil && !(errors.Is(err, io.EOF) && int64(read) == n) {
			return projectionPreparation{}, err
		}
		if livesync.LooksCompressed(head[:n]) {
			return projectionPreparation{}, errors.New("压缩或归档源不能投影")
		}
	}
	id, err := fileidentity.ID(item.File)
	if err != nil {
		return projectionPreparation{}, err
	}
	identityOK := state.Generation == 0 || state.Offset == 0 || (id == state.Identity && state.Offset <= size)
	cuts := []int64{0, min(int64(512), size)}
	if identityOK && state.Generation > 0 && state.Offset > 0 {
		cuts = append(cuts, state.Offset)
	}
	proofs, err := livesync.MultiPrefixDigest(ctx, f, cuts)
	if err != nil {
		return projectionPreparation{}, err
	}
	if identityOK && state.Generation > 0 && state.Offset > 0 && proofs[state.Offset].SHA256 != state.PrefixSHA256 {
		identityOK = false
	}
	fileHead := proofs[min(int64(512), size)].SHA256
	if identityOK && state.Generation > 0 && state.Offset > 0 {
		fileHead = state.FileHeadHash
	}
	from := int64(0)
	if identityOK && state.Generation > 0 {
		from = state.Offset
	}
	if from < 0 || from > size {
		return projectionPreparation{}, livesync.ErrPrefixInvalid
	}
	lim := livesync.ReadLimits{MaxRecords: livesync.MaxProjectionRecords, MaxBytes: livesync.MaxProjectionBytes, HeadBytes: 1 << 20}
	decode := func(raw []byte) []sessions.Message { messages, _ := adapter.Decode(raw); return messages }
	read := func(offset int64) ([]livesync.SourceRecord, error) {
		seed := proofs[offset]
		return livesync.ReadRawRecordsHashed(ctx, io.NewSectionReader(f, offset, size-offset), offset, lim, decode, seed)
	}
	l.transcriptReads.Add(1)
	records, err := read(from)
	if err != nil {
		return projectionPreparation{}, err
	}
	batch, err := planBoundedProjection(state, fileHead, identityOK, size, records)
	if errors.Is(err, livesync.ErrNeedFullRead) {
		records, err = read(0)
		if err == nil {
			batch, err = planBoundedProjection(state, fileHead, identityOK, size, records)
		}
	}
	if err != nil {
		return projectionPreparation{}, err
	}
	boundaries := map[int64]livesync.PrefixProof{0: proofs[0]}
	if identityOK && state.Generation > 0 {
		boundaries[state.Offset] = proofs[state.Offset]
	}
	for _, record := range records {
		if record.EndProof != nil {
			boundaries[record.EndOffset] = *record.EndProof
		}
	}
	if !batch.Empty() {
		proof, ok := boundaries[batch.End.Offset]
		if !ok {
			return projectionPreparation{}, fmt.Errorf("projection end has no exact-byte proof")
		}
		batch.Identity, batch.PrefixSHA256 = id, proof.SHA256
	}
	if err := ctx.Err(); err != nil {
		return projectionPreparation{}, err
	}
	if err := safefs.Unchanged(f, item.File, info); err != nil {
		return projectionPreparation{}, err
	}
	return projectionPreparation{Batch: batch, Proofs: boundaries}, nil
}
