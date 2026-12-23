//go:build !linux

package main

import "context"

func watchTransferEvents(context.Context, rtorrentClient, func()) {}
