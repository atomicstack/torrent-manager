package api

// Transfer is a snapshot from rTorrent. Rates are in bytes per second.
type Transfer struct {
	Hash      string `json:"hash"`
	Name      string `json:"name"`
	Directory string `json:"directory"`
	Running   bool   `json:"running"`
	Complete  bool   `json:"complete"`
	Size      int64  `json:"size"`
	Completed int64  `json:"completed"`
	Down      int64  `json:"down"`
	Up        int64  `json:"up"`
	AddedAt   int64  `json:"added_at,omitempty"` // unix seconds
}

type TransfersResponse struct {
	Transfers []Transfer `json:"transfers"`
	Roots     []string   `json:"roots"`
}
