//go:build !linux

package inbound

func (*udpListener) startBatch() bool { return false }

func udpPacketTruncated(int) bool { return false }
