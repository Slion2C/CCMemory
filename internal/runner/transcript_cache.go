package runner

import (
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"time"
)

type transcriptCache struct {
	scan     lineage.Transcript
	size     int64
	modified time.Time
	digest   string
}

func prefixDigest(f *os.File, n int64) (string, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.CopyN(h, f, n); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
func (p *ProtocolRunner) readObserved(ctx context.Context, item sessions.Session, id string) (lineage.Transcript, error) {
	f, err := os.Open(item.File)
	if err != nil {
		return lineage.Transcript{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return lineage.Transcript{}, err
	}
	if p.transcriptCache == nil {
		p.transcriptCache = map[string]transcriptCache{}
	}
	cached, ok := p.transcriptCache[id]
	if ok && info.Size() == cached.size && info.ModTime() == cached.modified {
		return cached.scan, nil
	}
	var scan lineage.Transcript
	if ok && info.Size() < cached.scan.Cut.Offset {
		ok = false
	}
	if ok && info.Size() >= cached.scan.Cut.Offset {
		digest, e := prefixDigest(f, cached.scan.Cut.Offset)
		if e == nil && digest == cached.digest {
			scan, err = lineage.ExtendTranscript(ctx, f, p.Adapters[item.Agent], cached.scan)
		} else {
			ok = false
		}
	}
	if !ok {
		if _, err = f.Seek(0, io.SeekStart); err != nil {
			return scan, err
		}
		scan, err = lineage.ReadTranscript(ctx, f, p.Adapters[item.Agent])
	}
	if err != nil {
		return scan, err
	}
	digest, err := prefixDigest(f, scan.Cut.Offset)
	if err != nil {
		return scan, err
	}
	p.transcriptCache[id] = transcriptCache{scan: scan, size: info.Size(), modified: info.ModTime(), digest: digest}
	return scan, nil
}
