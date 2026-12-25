package wire

// overview is the Overview tab of the admin pages.
var overview = Contract{
	Kind: Overview,
	Events: []Event{
		{Name: "overview", Body: HTML},
	},
}
