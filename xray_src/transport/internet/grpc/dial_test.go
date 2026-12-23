package grpc

import (
	"context"
	"testing"

	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/transport/internet"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
)

func TestScopedGRPCClientClosesWithInstance(t *testing.T) {
	base, cancel := context.WithCancel(context.Background())
	ctx, _ := internet.NewSystemDialerContext(base)
	settings := &internet.MemoryStreamConfig{ProtocolName: "grpc", ProtocolSettings: &Config{ServiceName: "test"}}
	dest := net.TCPDestination(net.ParseAddress("127.0.0.1"), 1)
	d := &dialer{ctx: ctx, settings: settings, clients: make(map[net.Destination]*grpc.ClientConn)}
	client, err := d.getGrpcClient(ctx, dest)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	cancel()
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if len(d.clients) != 0 || client.GetState() != connectivity.Shutdown {
		t.Fatalf("closed dialer retained gRPC client: state=%v", client.GetState())
	}
	if _, err := d.getGrpcClient(ctx, dest); err == nil {
		t.Fatal("canceled instance accepted a new client")
	}
}
