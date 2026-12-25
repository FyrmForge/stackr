package wire

// problems is the header's problem banner.
var problems = Contract{
	Kind: Problems,
	Events: []Event{
		{Name: "problems", Body: HTML},
	},
}
