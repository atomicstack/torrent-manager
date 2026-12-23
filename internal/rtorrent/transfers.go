package rtorrent

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/atomicstack/torrent-manager/internal/api"
)

// Transfers fetches the whole dashboard in one SCGI call. Keep the cheaper
// ListTorrents for clients that only need names and hashes.
func (c *Client) Transfers() ([]api.Transfer, error) {
	rows, err := c.callStringMatrix("d.multicall2", xmlString(""), xmlString("main"),
		xmlString("d.hash="), xmlString("d.name="), xmlString("d.directory="),
		xmlString("d.state="), xmlString("d.complete="), xmlString("d.size_bytes="),
		xmlString("d.completed_bytes="), xmlString("d.down.rate="), xmlString("d.up.rate="),
		xmlString("d.custom=addtime"), xmlString("d.timestamp.started="))
	if err != nil {
		return nil, err
	}
	out := make([]api.Transfer, 0, len(rows))
	for _, row := range rows {
		if len(row) != 11 {
			return nil, fmt.Errorf("rtorrent: expected 11 transfer fields, got %d", len(row))
		}
		item := api.Transfer{Hash: strings.ToUpper(row[0]), Name: row[1], Directory: row[2], Running: row[3] == "1", Complete: row[4] == "1"}
		for i, dst := range []*int64{&item.Size, &item.Completed, &item.Down, &item.Up} {
			*dst, err = strconv.ParseInt(row[i+5], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("rtorrent: invalid transfer metric: %w", err)
			}
		}
		item.AddedAt = addedAt(row[9], row[10])
		out = append(out, item)
	}
	return out, nil
}

// SetRunning starts or stops one torrent without erasing any data.
func (c *Client) SetRunning(hash string, running bool) error {
	method := "d.stop"
	if running {
		method = "d.start"
	}
	_, err := c.call(method, xmlString(hash))
	return err
}

// ruTorrent's addtime often has a trailing newline. Older transfers may
// predate the hook, in which case use rTorrent's start timestamp.
func addedAt(custom, started string) int64 {
	for _, raw := range []string{custom, started} {
		if n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// RegisterTransferEvents adds a private key to each event's multi-method.
// The marker path is embedded in an rTorrent command, so reject all syntax
// characters. No shell, external command, or torrent fields are involved.
func (c *Client) RegisterTransferEvents(path string) error {
	if !regexp.MustCompile(`^/[a-zA-Z0-9_./-]+$`).MatchString(path) {
		return fmt.Errorf("invalid transfer event path")
	}
	for _, event := range []string{"finished", "inserted_new", "paused", "resumed", "erased"} {
		args := []xmlValue{xmlString(""), xmlString("event.download." + event), xmlString("seedctl_live")}
		exists, err := c.call("method.has_key", args...)
		if err != nil {
			return err
		}
		if exists == "1" {
			continue
		}
		if _, err := c.call("method.set_key", append(args, xmlString("file.append="+path+",1"))...); err != nil {
			return err
		}
	}
	return nil
}
