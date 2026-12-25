package wire

// move follows an environment's placement and move progress.
var move = Contract{
	Kind: Move,
	Events: []Event{
		{Name: "move", Body: HTML},
		{Name: "placement", Body: Trigger},
		{Name: "promotion", Body: Trigger},
	},
}
