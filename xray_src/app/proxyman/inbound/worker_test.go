package inbound

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol/udp"
	"github.com/xtls/xray-core/transport/internet"
)

var (
	testSource = net.UDPDestination(net.LocalHostIP, 42001)
	testTarget = net.UDPDestination(net.IPAddress([]byte{1, 1, 1, 1}), 53)
)

func testUDPListener(t *testing.T) *udpListener {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	l := &udpListener{ctx: ctx, cancel: cancel, local: net.UDPDestination(net.LocalHostIP, 7892),
		recvOrigDest: true, activeConn: make(map[udpSessionKey]*udpSessionConn)}
	t.Cleanup(func() {
		cancel()
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, conn := range l.activeConn {
			l.closeConn(conn)
		}
	})
	return l
}

func testSession(l *udpListener, target net.Destination) (*udpSessionConn, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sessionLocked(testSource, target)
}

func TestUDPConnCloseDiscardsBufferedPackets(t *testing.T) {
	l := testUDPListener(t)
	conn, _ := testSession(l, testTarget)
	packet := buf.FromOwnedBytes([]byte("queued packet"))
	if err := conn.writer.WriteMultiBuffer(buf.MultiBuffer{packet}); err != nil {
		t.Fatal(err)
	}
	pending := buf.FromOwnedBytes([]byte("pending"))
	conn.pending = buf.MultiBuffer{pending}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if packet.Bytes() != nil || pending.Bytes() != nil || conn.ctx.Err() != context.Canceled {
		t.Fatal("closed UDP connection retained a packet or context")
	}
	if mb, err := conn.reader.ReadMultiBuffer(); err == nil || mb != nil {
		buf.ReleaseMulti(mb)
		t.Fatalf("closed read = %v, %v", mb, err)
	}
}

func TestUDPWorkerCloseCancelsSessions(t *testing.T) {
	l := testUDPListener(t)
	conn, _ := testSession(l, testTarget)
	l.cancel()
	packet := buf.FromOwnedBytes([]byte("after shutdown"))
	l.handlePacket(&udp.Packet{Payload: packet, Source: testSource, Target: testTarget})
	if conn.ctx.Err() != context.Canceled || packet.Bytes() != nil {
		t.Fatal("closed listener accepted another packet or failed to cancel session")
	}
}

func TestUDPOldSessionCannotRemoveReplacement(t *testing.T) {
	l := testUDPListener(t)
	old, _ := testSession(l, testTarget)
	old.Close()
	replacement, existing := testSession(l, testTarget)
	if existing || replacement == old {
		t.Fatal("closed session was reused")
	}
	old.Close()
	if got, existing := testSession(l, testTarget); !existing || got != replacement {
		t.Fatal("old session completion removed the replacement")
	}
}

func TestUDPWorkerExpiryCancelsAndDiscards(t *testing.T) {
	l := testUDPListener(t)
	conn, _ := testSession(l, testTarget)
	packet := buf.FromOwnedBytes([]byte("expired packet"))
	if err := conn.writer.WriteMultiBuffer(buf.MultiBuffer{packet}); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1<<31+5, 0)
	conn.lastActivity.Store(int32(now.Unix() - 121))
	l.clean(now)
	if conn.ctx.Err() != context.Canceled || packet.Bytes() != nil || len(l.activeConn) != 0 {
		t.Fatal("expired session retained context, packets or map entry")
	}
}

func TestUDPWorkerConcurrentCloseAndReplacement(t *testing.T) {
	l := testUDPListener(t)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 8 {
		wg.Go(func() {
			<-start
			for range 100 {
				conn, _ := testSession(l, testTarget)
				if conn == nil {
					return
				}
				conn.writer.WriteMultiBuffer(buf.MultiBuffer{buf.FromOwnedBytes([]byte("racing packet"))})
				conn.Close()
			}
		})
	}
	wg.Go(func() { <-start; l.cancel() })
	close(start)
	wg.Wait()
	if len(l.activeConn) != 0 {
		t.Fatal("shutdown raced with a new UDP session")
	}
}

func TestUDPConnectionReaderContract(t *testing.T) {
	var conn any = &udpSessionConn{}
	if _, ok := conn.(buf.Reader); !ok {
		t.Fatal("UDP connection lost packet reader")
	}
	if _, ok := conn.(buf.TimeoutReader); ok {
		t.Fatal("UDP connection must retain dispatcher-owned sniffing deadlines")
	}
}

func TestTransparentUDPSessionsKeepDestination(t *testing.T) {
	l := testUDPListener(t)
	first, _ := testSession(l, testTarget)
	if repeat, ok := testSession(l, testTarget); !ok || repeat != first {
		t.Fatal("same flow does not reuse its session")
	}
	for _, dest := range []net.Destination{
		net.UDPDestination(net.IPAddress([]byte{9, 9, 9, 9}), 53),
		net.UDPDestination(testTarget.Address, 443),
	} {
		second, exists := testSession(l, dest)
		original, _ := internet.OriginalDestinationFromContext(second.ctx)
		if exists || first == second || original != dest {
			t.Fatalf("transparent session shared across destinations: %v", dest)
		}
	}
}

func TestOrdinaryUDPConeSessionKeyUnchanged(t *testing.T) {
	l := testUDPListener(t)
	l.recvOrigDest = false
	first, _ := testSession(l, testTarget)
	if second, exists := testSession(l, net.UDPDestination(testTarget.Address, 443)); !exists || first != second {
		t.Fatal("non-transparent full-cone behavior changed")
	}
}
