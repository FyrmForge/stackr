package wire

// metrics sends each round's points, shaped like the window the page holds.
var metrics = Contract{
	Kind: Metrics,
	Events: []Event{
		{Name: "points", Body: JSON, Types: []string{"service.Series", "service.TileMetricsOut"}},
	},
}
