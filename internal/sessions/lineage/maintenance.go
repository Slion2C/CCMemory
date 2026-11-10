package lineage

// MaintenanceDevice returns the durable maintainer, including a conservative
// migration for rows written before maintenanceDeviceId existed. A pending or
// failed acquisition has epoch zero and cannot outrank a successful activation.
func (s State) MaintenanceDevice() string {
	if s.MaintenanceDeviceID != "" {
		return s.MaintenanceDeviceID
	}
	var epoch int64
	var device string
	for _, run := range s.Runs {
		if run.Epoch > epoch {
			epoch, device = run.Epoch, run.Runtime.DeviceID
		}
	}
	if device == "" && s.Lease != nil {
		device = s.Lease.Runtime.DeviceID
	}
	return device
}

// CanObserve permits initial import or observation by the established
// maintainer. Other devices must acquire a managed lease to take responsibility.
func (s State) CanObserve(device string) bool {
	owner := s.MaintenanceDevice()
	return owner == "" || owner == device
}
