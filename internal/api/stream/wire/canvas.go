package wire

// canvas is the home canvas: footer strips, the graph and the traffic panel.
var canvas = Contract{
	Kind: Canvas,
	Events: []Event{
		{Name: "footer:*", Body: HTML},
		{Name: "graph", Body: HTML},
		{Name: "releases", Body: HTML},
		{Name: "traffic", Body: HTML},
	},
}
