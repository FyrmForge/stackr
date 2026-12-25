package wire

// cluster is the cluster map: the graph and the window's release rows.
var cluster = Contract{
	Kind: Cluster,
	Events: []Event{
		{Name: "graph", Body: HTML},
		{Name: "releases", Body: HTML},
	},
}
