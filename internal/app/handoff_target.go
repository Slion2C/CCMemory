package app

import (
	"context"
	"errors"
	"fmt"

	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffhub"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions/lineage"
)

// handoffTargetLineage implements handoffhub.TargetLineageCreator through the
// lineage authority. The Hub handoff service never writes protocol_lineages.
type handoffTargetLineage struct {
	protocol *lineage.Service
}

func (h handoffTargetLineage) CreateHandoffTarget(ctx context.Context, caller handoff.Caller, sourceLineageID, targetLineageID, targetAgent, expectedSourceHead string) error {
	if h.protocol == nil {
		return errors.New("Hub 未配置交接谱系服务")
	}
	_, err := h.protocol.CreateHandoffTarget(ctx, lineage.Caller{
		Principal: caller.Principal,
		DeviceID:  caller.DeviceID,
		Admin:     caller.Admin,
		Repos:     caller.Repos,
	}, sourceLineageID, targetLineageID, targetAgent, expectedSourceHead)
	return mapHandoffLineageError(err)
}

func (h handoffTargetLineage) DiscardHandoffTarget(ctx context.Context, caller handoff.Caller, sourceLineageID, targetLineageID, expectedSourceHead string) error {
	if h.protocol == nil {
		return errors.New("Hub 未配置交接谱系服务")
	}
	err := h.protocol.DiscardHandoffTarget(ctx, lineage.Caller{
		Principal: caller.Principal,
		DeviceID:  caller.DeviceID,
		Admin:     caller.Admin,
		Repos:     caller.Repos,
	}, sourceLineageID, targetLineageID, expectedSourceHead)
	return mapHandoffLineageError(err)
}

// handoffTargetBinder binds the target device's native copy and imports its
// first history window through one lineage transaction.
type handoffTargetBinder struct {
	protocol *lineage.Service
}

func (h handoffTargetBinder) BindHandoffTarget(ctx context.Context, in handoffhub.TargetBinding) (string, error) {
	if h.protocol == nil {
		return "", errors.New("Hub 未配置交接谱系服务")
	}
	copyID := runner.PhysicalCopyID(in.DeviceID, in.HomeID, in.FileInstanceID, in.NativeKey)
	_, err := h.protocol.BindHandoffTarget(ctx, lineage.HandoffTargetBinding{
		TargetLineageID: in.TargetLineageID,
		SourceLineageID: in.SourceLineageID,
		CopyID:          copyID,
		DeviceID:        in.DeviceID,
		HomeID:          in.HomeID,
		FileInstanceID:  in.FileInstanceID,
		NativeKey:       in.NativeKey,
		ThreadID:        in.ThreadID,
		CWD:             in.CWD,
		NativePath:      in.NativePath,
		Lines:           in.Lines,
	})
	if err != nil {
		return "", mapHandoffLineageError(err)
	}
	return copyID, nil
}

func mapHandoffLineageError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, lineage.ErrForbidden):
		return handoff.ErrForbidden
	case errors.Is(err, lineage.ErrMissing):
		return handoff.ErrSourceNotBound
	case errors.Is(err, lineage.ErrConflict), errors.Is(err, lineage.ErrFenced):
		return fmt.Errorf("%w：%v", handoff.ErrConflict, err)
	default:
		return err
	}
}
