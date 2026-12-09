package service

// SetUpgradeHeld sets the upgrade hold, as a running helper does. Tests only.
func (o *Orchestrator) SetUpgradeHeld(on bool) { o.upgrading.Store(on) }
