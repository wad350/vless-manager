package inbound

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/common/errors"
	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/pipe"
	"github.com/xtls/xray-core/common/protocol/udp"
	"github.com/xtls/xray-core/transport/internet"
	"github.com/xtls/xray-core/transport/internet/stat"
)

const (
	udpHubCapacity           = 256
	udpSessionCleanupPeriod  = time.Minute
	udpSessionIdleTimeout    = 2 * time.Minute
	udpSessionPipeBufferSize = 16 * 1024
)

func (w *inboundWorker) listenUDP(ctx context.Context) (internet.Listener, error) {
	address := w.gateway.Address
	port := w.gateway.Port
	streamSettings := w.handler.StreamSettings

	pktConn, err := streamSettings.FinalMask.ListenUDP(ctx, &net.UDPAddr{IP: address.IP(), Port: int(port)})
	if err != nil {
		return nil, err
	}
	errors.LogInfo(ctx, "listening UDP on ", address, ":", port)

	ctx, cancel := context.WithCancel(ctx)
	udpConn, _ := pktConn.(*net.UDPConn)
	recvOrigDest := streamSettings.SocketSettings != nil && streamSettings.SocketSettings.ReceiveOriginalDestAddress
	l := &udpListener{
		worker:       w,
		ctx:          ctx,
		cancel:       cancel,
		conn:         pktConn,
		udpConn:      udpConn,
		recvOrigDest: recvOrigDest,
		cache:        make(chan *udp.Packet, udpHubCapacity),
		local:        net.DestinationFromAddr(pktConn.LocalAddr()),
		activeConn:   make(map[udpSessionKey]*udpSessionConn),
		done:         make(chan struct{}),
	}
	go l.readLoop()
	go l.dispatchLoop()
	return l, nil
}

// A transparent socket may receive multiple destinations from one client port.
type udpSessionKey struct {
	source, target net.Destination
}

type udpListener struct {
	worker       *inboundWorker
	ctx          context.Context
	cancel       context.CancelFunc
	conn         net.PacketConn
	udpConn      *net.UDPConn
	recvOrigDest bool
	cache        chan *udp.Packet
	local        net.Destination

	mu         sync.Mutex
	activeConn map[udpSessionKey]*udpSessionConn
	done       chan struct{}
	closeErr   error
}

func (l *udpListener) Addr() net.Addr { return l.conn.LocalAddr() }

func (l *udpListener) Close() error {
	l.cancel()
	<-l.done
	return l.closeErr
}

func (l *udpListener) writeTo(payload []byte, dest net.Destination) (int, error) {
	return l.conn.WriteTo(payload, &net.UDPAddr{
		IP:   dest.Address.IP(),
		Port: int(dest.Port),
	})
}

func (l *udpListener) readLoop() {
	defer close(l.cache)
	if l.startBatch() {
		return
	}

	oobBytes := make([]byte, 256)
	for {
		buffer := buf.New()
		var noob, flags int
		var udpAddr *net.UDPAddr
		rawBytes := buffer.ExtendForRead(buf.Size)

		var n int
		var err error
		if l.udpConn != nil {
			n, noob, flags, udpAddr, err = internet.ReadUDPMsg(l.udpConn, rawBytes, oobBytes)
		} else {
			var addr net.Addr
			n, addr, err = l.conn.ReadFrom(rawBytes)
			if err == nil {
				udpAddr = addr.(*net.UDPAddr)
			}
		}

		if err != nil {
			errors.LogInfoInner(context.Background(), err, "failed to read UDP msg")
			buffer.Release()
			return
		}
		if udpPacketTruncated(flags) {
			udp.RecordTruncated()
			buffer.Release()
			continue
		}
		buffer.Resize(0, int32(n))
		if buffer.IsEmpty() {
			buffer.Release()
			continue
		}

		l.enqueue(buffer, udpAddr, oobBytes[:noob])
	}
}

func (l *udpListener) enqueue(buffer *buf.Buffer, source *net.UDPAddr, oob []byte) {
	udp.RecordReceived()
	packet := &udp.Packet{
		Payload: buffer,
		Source:  net.UDPDestination(net.IPAddress(source.IP), net.Port(source.Port)),
	}
	if l.recvOrigDest && len(oob) > 0 {
		packet.Target = internet.RetrieveOriginalDest(oob)
	}
	select {
	case l.cache <- packet:
	default:
		udp.RecordQueueDrop()
		buffer.Release()
	}
}

func (l *udpListener) dispatchLoop() {
	ticker := time.NewTicker(udpSessionCleanupPeriod)
	defer func() {
		ticker.Stop()
		l.cancel()
		l.mu.Lock()
		for _, conn := range l.activeConn {
			l.closeConn(conn)
		}
		l.mu.Unlock()

		l.closeErr = l.conn.Close()
		for packet := range l.cache {
			packet.Payload.Release()
		}
		close(l.done)
	}()

	for l.ctx.Err() == nil {
		select {
		case <-l.ctx.Done():
			return
		case now := <-ticker.C:
			l.clean(now)
		case packet, ok := <-l.cache:
			if !ok {
				return
			}
			l.handlePacket(packet)
		}
	}
}

func (l *udpListener) handlePacket(packet *udp.Packet) {
	if packet.Target.IsValid() {
		packet.Payload.UDP = &packet.Target
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	conn, exists := l.sessionLocked(packet.Source, packet.Target)
	if conn == nil {
		packet.Payload.Release()
		return
	}
	conn.updateActivity()
	_ = conn.writer.WriteMultiBuffer(buf.MultiBuffer{packet.Payload})
	if !exists {
		go l.worker.handle(conn.ctx, conn)
	}
}

func (l *udpListener) sessionLocked(source, target net.Destination) (*udpSessionConn, bool) {
	if l.ctx.Err() != nil {
		return nil, false
	}
	key := udpSessionKey{source: source}
	if l.recvOrigDest {
		key.target = target
	}
	if conn := l.activeConn[key]; conn != nil {
		return conn, true
	}

	reader, writer := pipe.New(pipe.DiscardOverflow(), pipe.WithSizeLimit(udpSessionPipeBufferSize), pipe.OnDiscard(udp.RecordPipeDrop))
	ctx, cancel := context.WithCancel(l.ctx)
	if target.IsValid() {
		ctx = internet.ContextWithOriginalDestination(ctx, target)
	}
	conn := &udpSessionConn{
		listener: l, key: key,
		remote: source.RawNetAddr(), local: l.localAddr(source),
		reader: reader, writer: writer,
		ctx: ctx, cancel: cancel,
	}
	l.activeConn[key] = conn
	return conn, false
}

func (l *udpListener) clean(now time.Time) {
	nowSec := int32(now.Unix())
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, conn := range l.activeConn {
		// Modular subtraction is valid across epoch wrap for this short interval.
		if nowSec-conn.lastActivity.Load() > int32(udpSessionIdleTimeout/time.Second) {
			l.closeConn(conn)
		}
	}
}

// closeConn removes the current session and releases its queued packets. l.mu must be held.
func (l *udpListener) closeConn(conn *udpSessionConn) {
	if l.activeConn[conn.key] != conn {
		return
	}

	delete(l.activeConn, conn.key)
	conn.cancel()
	_ = conn.writer.Close()

	// Wake any blocked reader before taking its lock to release the pending packets.
	conn.reader.Interrupt()
	conn.readMu.Lock()
	conn.pending = buf.ReleaseMulti(conn.pending)
	conn.readMu.Unlock()
}

func (l *udpListener) localAddr(source net.Destination) net.Addr {
	local := l.local
	if local.Address == net.AnyIP || local.Address == net.AnyIPv6 {
		switch {
		case source.Address.Family().IsIPv4():
			local.Address = net.AnyIP
		case source.Address.Family().IsIPv6():
			local.Address = net.AnyIPv6
		}
	}
	return local.RawNetAddr()
}

type udpSessionConn struct {
	listener     *udpListener
	key          udpSessionKey
	remote       net.Addr
	local        net.Addr
	reader       *pipe.Reader
	writer       *pipe.Writer
	ctx          context.Context
	cancel       context.CancelFunc
	lastActivity atomic.Int32
	readMu       sync.Mutex
	pending      buf.MultiBuffer
}

var (
	_ buf.Reader      = (*udpSessionConn)(nil)
	_ stat.Connection = (*udpSessionConn)(nil)
)

func (c *udpSessionConn) updateActivity() {
	c.lastActivity.Store(int32(time.Now().Unix()))
}

func (c *udpSessionConn) ReadMultiBuffer() (buf.MultiBuffer, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()

	mb := c.pending
	c.pending = nil
	if len(mb) == 0 {
		var err error
		mb, err = c.reader.ReadMultiBuffer()
		if err != nil {
			return nil, err
		}
	}
	udp.RecordDispatched(len(mb))
	c.recordRead(mb.Len())
	return mb, nil
}

func (c *udpSessionConn) Read(p []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()

	if len(c.pending) == 0 {
		var err error
		c.pending, err = c.reader.ReadMultiBuffer()
		if err != nil {
			return 0, err
		}
	}
	var packet *buf.Buffer
	c.pending, packet = buf.SplitFirst(c.pending)
	udp.RecordDispatched(1)
	c.recordRead(packet.Len())
	n := copy(p, packet.Bytes())
	packet.Release()
	return n, nil
}

func (c *udpSessionConn) recordRead(size int32) {
	c.updateActivity()
	if counter := c.listener.worker.handler.UplinkCounter; counter != nil {
		counter.Add(int64(size))
	}
}

func (c *udpSessionConn) Write(b []byte) (int, error) {
	// Protocol sessions may outlive the receive queue and reply through the shared socket.
	n, err := c.listener.writeTo(b, c.key.source)
	if counter := c.listener.worker.handler.DownlinkCounter; counter != nil {
		counter.Add(int64(n))
	}
	if err == nil {
		c.updateActivity()
	}
	return n, err
}

func (c *udpSessionConn) Close() error {
	c.listener.mu.Lock()
	defer c.listener.mu.Unlock()
	c.listener.closeConn(c)
	return nil
}

func (c *udpSessionConn) RemoteAddr() net.Addr { return c.remote }
func (c *udpSessionConn) LocalAddr() net.Addr  { return c.local }

func (*udpSessionConn) SetDeadline(time.Time) error      { return nil }
func (*udpSessionConn) SetReadDeadline(time.Time) error  { return nil }
func (*udpSessionConn) SetWriteDeadline(time.Time) error { return nil }
