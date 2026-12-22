package web

// testEntryLinks mirrors the server's link data for one booking card.
type testEntryLinks struct {
	Main    string
	Helpers []struct {
		ID    int64
		Label string
	}
	Void, Delete       string
	VoidIDs, DeleteIDs string
}
