package hub

import devices "agentrepo/internal/devices"

// PairRequest is the body a runner sends to redeem a pairing code.
type PairRequest = devices.PairInput

// RunnerFrame is one control-channel message.
type RunnerFrame = devices.Presence
