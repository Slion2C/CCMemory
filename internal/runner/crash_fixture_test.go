package runner

// ReleaseCrashFixtureLocks simulates OS lock release after a crashed fixture.
// It deliberately performs no process stop, receipt write or runtime release.
func ReleaseCrashFixtureLocks(p *ProtocolRunner) {
	for _, release := range p.homeLocks {
		release()
	}
	p.homeLocks = map[string]func(){}
}
