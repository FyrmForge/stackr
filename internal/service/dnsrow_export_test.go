package service

// HoldDNSRowForTest takes the lock a manage and an unmanage of managed
// domain row id take, and returns what releases it.
func (o *Orchestrator) HoldDNSRowForTest(id string) func() { return o.rowLock(id) }

// ManagingForTest says a manage of zone through connection id is running.
func (o *Orchestrator) ManagingForTest(id, zone string) bool {
	_, ok := o.managing.Load(id + " " + zone)
	return ok
}
