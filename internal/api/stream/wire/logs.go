package wire

// logs follows one log. "line" is a batch of rows, "reset" says to empty the
// pane because what follows does not continue it.
var logs = Contract{
	Kind: Logs,
	Events: []Event{
		{Name: "line", Body: HTML},
		{Name: "reset", Body: Trigger},
		{Name: "end", Body: End},
	},
}
