package wire

// address is a node's address block and the domains page's address changes.
var address = Contract{
	Kind: Address,
	Events: []Event{
		{Name: "address", Body: HTML},
		{Name: "changes", Body: HTML},
	},
}
