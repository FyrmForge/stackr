package service

// withSetup runs f once inside New, after every Orchestrator field exists and
// before any background loop or boot step: the only race-free place for a
// test to swap a field. Several compose in order.
func withSetup(f func(*Orchestrator)) Option {
	return func(o *options) {
		prev := o.setup
		o.setup = func(orch *Orchestrator) {
			if prev != nil {
				prev(orch)
			}
			f(orch)
		}
	}
}

// withoutHostBoot keeps New's boot from the real-host steps (registry, system
// image publish) when withSetup gives it a local worker.
func withoutHostBoot() Option { return func(o *options) { o.noHostBoot = true } }

// withUnpublished leaves the stackr publish open after boot: a boot
// mid-publish.
func withUnpublished() Option { return func(o *options) { o.holdPublished = true } }

// optionsOf is the options opts build, for a rig that reads one.
func optionsOf(opts []Option) (o options) {
	for _, f := range opts {
		f(&o)
	}
	return
}
