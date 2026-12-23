package api

// FetchRequest is delivered only to tmweb over the service mTLS connection.
// Link may contain a tracker passkey and must never be logged.
type FetchRequest struct {
	ID   string `json:"id"`
	Feed string `json:"feed"`
	Link string `json:"link"`
}
