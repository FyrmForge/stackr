package wire

// flip tells the page that a list moved and should be fetched again.
var flip = Contract{
	Kind: Flip,
	Events: []Event{
		{Name: "connectors", Body: Trigger},
		{Name: "tsheld", Body: Trigger},
		{Name: "tsmodal", Body: Trigger},
	},
}
