package wire

// drawer is the one stream of an open drawer (tile, instance, slice and
// outside connector). Regions are swapped by name; word, extbusy and domains
// only say that something moved, so the page fetches again.
var drawer = Contract{
	Kind: Drawer,
	Events: []Event{
		{Name: "actions", Body: HTML},
		{Name: "held", Body: HTML},
		{Name: "status", Body: HTML},
		{Name: "lastjob", Body: HTML},
		{Name: "urls", Body: HTML},
		{Name: "access", Body: HTML},
		{Name: "overview", Body: HTML},
		{Name: "pooler", Body: HTML},
		{Name: "members", Body: HTML},
		{Name: "failover", Body: HTML},
		{Name: "sync", Body: HTML},
		{Name: "job", Body: HTML},
		{Name: "slices", Body: HTML},
		{Name: "extensions", Body: HTML},
		{Name: "extplan", Body: HTML},
		{Name: "extupd", Body: HTML},
		{Name: "gone", Body: HTML},
		{Name: "word", Body: Trigger},
		{Name: "extbusy", Body: Trigger},
		{Name: "domains", Body: Trigger},
		{Name: "end", Body: End},
	},
}
