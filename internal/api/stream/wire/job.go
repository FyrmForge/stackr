package wire

// job follows a job's status body until the job ends.
var job = Contract{
	Kind: Job,
	Events: []Event{
		{Name: "update", Body: HTML},
		{Name: "end", Body: End},
	},
}
