package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"

	"github.com/atomicstack/torrent-manager/internal/rtorrent"
)

// An owner-created, private marker file opts a local Linux seed host in.
// Only a constant byte and newline are appended, never torrent metadata.
func watchTransferEvents(ctx context.Context, c rtorrentClient, notify func()) {
	client, ok := c.(*rtorrent.Client)
	if !ok {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	path := filepath.Join(home, "etc", "seedctl", "transfer.events")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return
	}
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		slog.Warn("transfer event listener unavailable")
		return
	}
	file := os.NewFile(uintptr(fd), "transfer events")
	defer file.Close()
	if _, err := syscall.InotifyAddWatch(fd, path, syscall.IN_MODIFY); err != nil {
		slog.Warn("could not watch transfer events")
		return
	}
	stop := context.AfterFunc(ctx, func() { file.Close() })
	defer stop()
	if err := client.RegisterTransferEvents(path); err != nil {
		slog.Warn("rTorrent transfer hooks unavailable", "err", err)
		return
	}
	slog.Info("watching rTorrent transfer events")
	var buf [4096]byte
	for ctx.Err() == nil {
		if _, err := file.Read(buf[:]); err != nil {
			return
		}
		notify()
	}
}
