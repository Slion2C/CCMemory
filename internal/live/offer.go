package livesync

import (
	"sync"

	"agentrepo/internal/sessions/lineage"
)

// Offer is the immutable snapshot and capability set one Runner step handed to
// the live worker. The worker never mutates a snapshot in place.
type Offer struct {
	Token       string
	Snapshot    lineage.Snapshot
	PrefixFence bool
	QuotaStatus bool
	Valid       bool
}

// OfferStore is the single owner of the latest Offer. Offer and tick run on
// different goroutines, so every read returns a complete value under one lock.
type OfferStore struct {
	mu    sync.Mutex
	offer Offer
}

// Set replaces the latest offer and learns the capabilities it advertises.
func (s *OfferStore) Set(token string, snap lineage.Snapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.offer = Offer{
		Token:       token,
		Snapshot:    snap,
		PrefixFence: supports(snap, lineage.CapabilityLivePrefixFence),
		QuotaStatus: supports(snap, lineage.CapabilityLiveQuotaStatus),
		Valid:       true,
	}
}

// Get returns the latest offer; Valid is false before the first step.
func (s *OfferStore) Get() Offer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.offer
}

// Learn refreshes only the capability flags without replacing the snapshot.
func (s *OfferStore) Learn(snap lineage.Snapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.offer.PrefixFence = supports(snap, lineage.CapabilityLivePrefixFence)
	s.offer.QuotaStatus = supports(snap, lineage.CapabilityLiveQuotaStatus)
}

// PrefixFence reports whether new live requests may opt into prefix fencing.
func (s *OfferStore) PrefixFence() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.offer.PrefixFence
}

// QuotaStatus reports whether new diagnostics may carry the quota code.
func (s *OfferStore) QuotaStatus() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.offer.QuotaStatus
}

func supports(snap lineage.Snapshot, capability string) bool {
	for _, value := range snap.Capabilities {
		if value == capability {
			return true
		}
	}
	return false
}
