package net

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	stdatomic "sync/atomic"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

// UDPConn is a udp connection provides Read/Write with context.
//
// Multiple goroutines may invoke methods on a UDPConn simultaneously.
// Writes are serialized to coordinate context deadlines. The underlying socket
// must not have its write deadline changed or be wrapped by another UDPConn.
type UDPConn struct {
	packetConn packetConn
	network    string
	connection *net.UDPConn
	errors     func(err error)
	closed     atomic.Bool
	// joinedGroups counts the memberships in joined, so that HasJoinedGroups
	// does not take groupsMu.
	joinedGroups stdatomic.Int32
	groupsMu     sync.Mutex
	// joined holds the memberships joined by JoinGroup and not left, so that
	// leaving a group joined otherwise, for example through NetConn, does not
	// cancel one of them.
	joined    map[groupMembership]struct{}
	writeOnce sync.Once
	writeGate chan struct{}
}

type ControlMessage struct {
	// For connection oriented packetConn the ControlMessage fields are ignored, only linux supports set control message.

	Dst     net.IP // destination address of the packet
	Src     net.IP // source address of the packet
	IfIndex int    // interface index, 0 means any interface
	// Group is set by the receiver when Dst is a broadcast address, which,
	// like a multicast one, addresses a group of endpoints (RFC 7252 section 8).
	// The udp/server package sets it; UDPConn.ReadWithOptions does not, as it
	// does not know the broadcast addresses of the local networks.
	Group bool
}

// IsGroup reports whether the packet was sent to a group: to a multicast
// address, to the broadcast address 255.255.255.255 or 169.254.255.255, or to
// a broadcast address that the receiver marked with Group.
func (c *ControlMessage) IsGroup() bool {
	return c != nil && (c.Group || c.Dst.IsMulticast() || isBroadcast(c.Dst))
}

// isBroadcast reports whether ip is a broadcast address known without the local networks: the limited
// broadcast address 255.255.255.255, or 169.254.255.255, the broadcast address of the IPv4 link-local
// network (RFC 3927, Section 2.1), which net.IP.IsLinkLocalUnicast reports as unicast.
func isBroadcast(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	return ip4.Equal(net.IPv4bcast) || (ip4[0] == 169 && ip4[1] == 254 && ip4[2] == 255 && ip4[3] == 255)
}

// ReplySource returns the address a reply to the packet is sent from: its
// destination, unless that addresses a group, which identifies no endpoint
// and must not be a source address (RFC 1122 section 3.2.1.3).
func (c *ControlMessage) ReplySource() net.IP {
	if c == nil || len(c.Dst) == 0 || c.IsGroup() {
		return nil
	}
	return append(net.IP(nil), c.Dst...)
}

func (c *ControlMessage) String() string {
	if c == nil {
		return ""
	}
	var sb strings.Builder
	if c.Dst != nil {
		fmt.Fprintf(&sb, "Dst: %s, ", c.Dst)
	}
	if c.Src != nil {
		fmt.Fprintf(&sb, "Src: %s, ", c.Src)
	}
	if c.IfIndex >= 1 {
		fmt.Fprintf(&sb, "IfIndex: %d, ", c.IfIndex)
	}
	if c.Group {
		sb.WriteString("Group, ")
	}
	return sb.String()
}

// ReplyIfIndex returns the interface a reply to the packet, sent back to peer, must leave through: the
// interface the packet arrived on when the exchange is link-local, otherwise 0, which leaves the choice
// to the routing table. The sender of a packet chooses the interface it arrives on, and a packet that
// carries a forged source address and arrives on another interface must not redirect the traffic for
// that address. A response to a multicast or broadcast request is unicast to the peer (RFC 7252,
// Section 8.2), so a group destination does not pin the reply either, nor does an unknown one. A
// link-local peer, or a link-local unicast destination, is reachable only on its own link, so the
// arrival interface is kept for it.
func (c *ControlMessage) ReplyIfIndex(peer net.IP) int {
	if c == nil {
		return 0
	}
	if peer.IsLinkLocalUnicast() || (c.Dst.IsLinkLocalUnicast() && !c.IsGroup()) {
		return c.IfIndex
	}
	return 0
}

// GetIfIndex returns the interface index of the network interface. 0 means no interface index specified.
func (c *ControlMessage) GetIfIndex() int {
	if c == nil {
		return 0
	}
	return c.IfIndex
}

type packetConn interface {
	SetWriteDeadline(t time.Time) error
	WriteTo(b []byte, cm *ControlMessage, dst net.Addr) (n int, err error)
	SetMulticastInterface(ifi *net.Interface) error
	SetMulticastHopLimit(hoplim int) error
	SetMulticastLoopback(on bool) error
	JoinGroup(ifi *net.Interface, group net.Addr) error
	LeaveGroup(ifi *net.Interface, group net.Addr) error
	ReadFrom(b []byte) (n int, cm *ControlMessage, src net.Addr, err error)
	SupportsControlMessage() bool
	IsIPv6() bool
}

type packetConnIPv4 struct {
	packetConn             *ipv4.PacketConn
	supportsControlMessage bool
}

func newPacketConnIPv4(p *ipv4.PacketConn) *packetConnIPv4 {
	if err := p.SetControlMessage(ipv4.FlagDst|ipv4.FlagInterface|ipv4.FlagSrc, true); err != nil {
		return &packetConnIPv4{packetConn: p, supportsControlMessage: false}
	}
	return &packetConnIPv4{packetConn: p, supportsControlMessage: true}
}

func (p *packetConnIPv4) SupportsControlMessage() bool {
	return p.supportsControlMessage
}

func (p *packetConnIPv4) IsIPv6() bool {
	return false
}

func (p *packetConnIPv4) SetMulticastInterface(ifi *net.Interface) error {
	return p.packetConn.SetMulticastInterface(ifi)
}

func (p *packetConnIPv4) SetWriteDeadline(t time.Time) error {
	return p.packetConn.SetWriteDeadline(t)
}

func (p *packetConnIPv4) WriteTo(b []byte, cm *ControlMessage, dst net.Addr) (n int, err error) {
	var c *ipv4.ControlMessage
	if cm != nil {
		c = &ipv4.ControlMessage{
			Src:     cm.Src,
			IfIndex: cm.IfIndex,
		}
	}
	return p.packetConn.WriteTo(b, c, dst)
}

func (p *packetConnIPv4) ReadFrom(b []byte) (int, *ControlMessage, net.Addr, error) {
	n, cm, src, err := p.packetConn.ReadFrom(b)
	if err != nil {
		return -1, nil, nil, err
	}
	var controlMessage *ControlMessage
	if p.supportsControlMessage && cm != nil {
		controlMessage = &ControlMessage{
			Dst:     cm.Dst,
			Src:     cm.Src,
			IfIndex: cm.IfIndex,
		}
	}
	return n, controlMessage, src, err
}

func (p *packetConnIPv4) SetMulticastHopLimit(hoplim int) error {
	return p.packetConn.SetMulticastTTL(hoplim)
}

func (p *packetConnIPv4) SetMulticastLoopback(on bool) error {
	return p.packetConn.SetMulticastLoopback(on)
}

func (p *packetConnIPv4) JoinGroup(ifi *net.Interface, group net.Addr) error {
	return p.packetConn.JoinGroup(ifi, group)
}

func (p *packetConnIPv4) LeaveGroup(ifi *net.Interface, group net.Addr) error {
	return p.packetConn.LeaveGroup(ifi, group)
}

type packetConnIPv6 struct {
	packetConn             *ipv6.PacketConn
	supportsControlMessage bool
}

func newPacketConnIPv6(p *ipv6.PacketConn) *packetConnIPv6 {
	if err := p.SetControlMessage(ipv6.FlagDst|ipv6.FlagInterface|ipv6.FlagSrc, true); err != nil {
		return &packetConnIPv6{packetConn: p, supportsControlMessage: false}
	}
	return &packetConnIPv6{packetConn: p, supportsControlMessage: true}
}

func (p *packetConnIPv6) SupportsControlMessage() bool {
	return p.supportsControlMessage
}

func (p *packetConnIPv6) IsIPv6() bool {
	return true
}

func (p *packetConnIPv6) SetMulticastInterface(ifi *net.Interface) error {
	return p.packetConn.SetMulticastInterface(ifi)
}

func (p *packetConnIPv6) SetWriteDeadline(t time.Time) error {
	return p.packetConn.SetWriteDeadline(t)
}

func (p *packetConnIPv6) ReadFrom(b []byte) (int, *ControlMessage, net.Addr, error) {
	n, cm, src, err := p.packetConn.ReadFrom(b)
	if err != nil {
		return -1, nil, nil, err
	}
	var controlMessage *ControlMessage
	if p.supportsControlMessage && cm != nil {
		controlMessage = &ControlMessage{
			Dst:     cm.Dst,
			Src:     cm.Src,
			IfIndex: cm.IfIndex,
		}
	}
	return n, controlMessage, src, err
}

func (p *packetConnIPv6) WriteTo(b []byte, cm *ControlMessage, dst net.Addr) (n int, err error) {
	var c *ipv6.ControlMessage
	if cm != nil {
		c = &ipv6.ControlMessage{
			Src:     cm.Src,
			IfIndex: cm.IfIndex,
		}
	}
	return p.packetConn.WriteTo(b, c, dst)
}

func (p *packetConnIPv6) SetMulticastHopLimit(hoplim int) error {
	return p.packetConn.SetMulticastHopLimit(hoplim)
}

func (p *packetConnIPv6) SetMulticastLoopback(on bool) error {
	return p.packetConn.SetMulticastLoopback(on)
}

func (p *packetConnIPv6) JoinGroup(ifi *net.Interface, group net.Addr) error {
	return p.packetConn.JoinGroup(ifi, group)
}

func (p *packetConnIPv6) LeaveGroup(ifi *net.Interface, group net.Addr) error {
	return p.packetConn.LeaveGroup(ifi, group)
}

// IsIPv6 return's true if addr is IPV6.
func IsIPv6(addr net.IP) bool {
	if ip := addr.To16(); ip != nil && ip.To4() == nil {
		return true
	}
	return false
}

var DefaultUDPConnConfig = UDPConnConfig{
	Errors: func(error) {
		// don't log any error from fails for multicast requests
	},
}

type UDPConnConfig struct {
	Errors func(err error)
}

func NewListenUDP(network, addr string, opts ...UDPOption) (*UDPConn, error) {
	listenAddress, err := net.ResolveUDPAddr(network, addr)
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP(network, listenAddress)
	if err != nil {
		return nil, err
	}
	return NewUDPConn(network, conn, opts...), nil
}

func newPacketConn(c *net.UDPConn) (packetConn, error) {
	laddr := c.LocalAddr()
	if laddr == nil {
		return nil, errors.New("invalid UDP connection")
	}
	addr, ok := laddr.(*net.UDPAddr)
	if !ok {
		return nil, fmt.Errorf("invalid address type(%T), UDP address expected", laddr)
	}
	return newPacketConnWithAddr(addr, c)
}

func newPacketConnWithAddr(addr *net.UDPAddr, c *net.UDPConn) (packetConn, error) {
	var pc packetConn
	if IsIPv6(addr.IP) {
		pc = newPacketConnIPv6(ipv6.NewPacketConn(c))
	} else {
		pc = newPacketConnIPv4(ipv4.NewPacketConn(c))
	}
	return pc, nil
}

// NewUDPConn creates connection over net.UDPConn.
func NewUDPConn(network string, c *net.UDPConn, opts ...UDPOption) *UDPConn {
	cfg := DefaultUDPConnConfig
	for _, o := range opts {
		o.ApplyUDP(&cfg)
	}
	pc, err := newPacketConn(c)
	if err != nil {
		panic(err)
	}

	return &UDPConn{
		network:    network,
		connection: c,
		packetConn: pc,
		errors:     cfg.Errors,
	}
}

// LocalAddr returns the local network address. The Addr returned is shared by all invocations of LocalAddr, so do not modify it.
func (c *UDPConn) LocalAddr() net.Addr {
	return c.connection.LocalAddr()
}

// RemoteAddr returns the remote network address. The Addr returned is shared by all invocations of RemoteAddr, so do not modify it.
func (c *UDPConn) RemoteAddr() net.Addr {
	return c.connection.RemoteAddr()
}

// Network name of the network (for example, udp4, udp6, udp)
func (c *UDPConn) Network() string {
	return c.network
}

// Close closes the connection.
func (c *UDPConn) Close() error {
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	return c.connection.Close()
}

func toPacketSrcIP(src *net.IP, p packetConn) net.IP {
	if src != nil {
		return *src
	}
	if p.IsIPv6() {
		return net.IPv6zero
	}
	return net.IPv4zero
}

func toControlMessage(p packetConn, iface *net.Interface, src *net.IP) *ControlMessage {
	if iface != nil || src != nil {
		ifaceIdx := 0
		if iface != nil {
			ifaceIdx = iface.Index
		}
		return &ControlMessage{
			Src:     toPacketSrcIP(src, p),
			IfIndex: ifaceIdx,
		}
	}
	return nil
}

func (c *UDPConn) writeToAddr(iface *net.Interface, src *net.IP, multicastHopLimit int, raddr *net.UDPAddr, buffer []byte) error {
	if c.closed.Load() {
		return ErrConnectionIsClosed
	}
	p, err := newPacketConnWithAddr(raddr, c.connection)
	if err != nil {
		return err
	}
	if iface != nil {
		if err = p.SetMulticastInterface(iface); err != nil {
			return err
		}
	}
	if err = p.SetMulticastHopLimit(multicastHopLimit); err != nil {
		return err
	}
	cm := toControlMessage(p, iface, src)
	_, err = p.WriteTo(buffer, cm, raddr)
	return err
}

func filterAddressesByNetwork(network string, ifaceAddrs []net.Addr) []net.Addr {
	filtered := make([]net.Addr, 0, len(ifaceAddrs))
	for _, srcAddr := range ifaceAddrs {
		addrMask := srcAddr.String()
		addr := strings.Split(addrMask, "/")[0]
		if strings.Contains(addr, ":") && network == "udp4" {
			continue
		}
		if !strings.Contains(addr, ":") && network == "udp6" {
			continue
		}
		filtered = append(filtered, srcAddr)
	}
	return filtered
}

func convAddrsToIps(ifaceAddrs []net.Addr) []net.IP {
	ips := make([]net.IP, 0, len(ifaceAddrs))
	for _, addr := range ifaceAddrs {
		addrMask := addr.String()
		addr := strings.Split(addrMask, "/")[0]
		ip := net.ParseIP(addr)
		if ip != nil {
			ips = append(ips, ip)
		}
	}
	return ips
}

var multicastInterfaces = net.Interfaces

type multicastTarget struct {
	iface   *net.Interface
	sources []*net.IP
	err     error
}

func multicastInterfaceTarget(iface *net.Interface, source *net.IP, raddr *net.UDPAddr) multicastTarget {
	target := multicastTarget{iface: iface}
	if iface == nil {
		target.err = errors.New("invalid interface")
		return target
	}
	if source != nil {
		target.sources = []*net.IP{source}
		return target
	}
	addrs, err := iface.Addrs()
	if err != nil {
		target.err = err
		return target
	}
	network := "udp4"
	if IsIPv6(raddr.IP) {
		network = "udp6"
	}
	for _, ip := range convAddrsToIps(filterAddressesByNetwork(network, addrs)) {
		ipAddr := ip
		target.sources = append(target.sources, &ipAddr)
	}
	return target
}

func discoverMulticastTargets(ctx context.Context, raddr *net.UDPAddr, opt MulticastOptions) ([]multicastTarget, error) {
	switch opt.IFaceMode {
	case MulticastAnyInterface:
		return nil, nil
	case MulticastSpecificInterface:
		return []multicastTarget{multicastInterfaceTarget(opt.Iface, opt.Source, raddr)}, nil
	case MulticastAllInterface:
		ifaces, err := multicastInterfaces()
		if err != nil {
			return nil, fmt.Errorf("cannot get interfaces for multicast connection: %w", err)
		}
		var targets []multicastTarget
		for i := range ifaces {
			if err := udpWriteContextError(ctx); err != nil {
				return nil, &requestnotsent.Error{Err: err}
			}
			iface := &ifaces[i]
			if iface.Flags&net.FlagMulticast == 0 || iface.Flags&net.FlagUp == 0 {
				continue
			}
			targets = append(targets, multicastInterfaceTarget(iface, opt.Source, raddr))
		}
		return targets, nil
	default:
		return nil, nil
	}
}

// WriteMulticast sends multicast to the remote multicast address.
// By default it is sent over all network interfaces and all compatible source IP addresses with hop limit 1.
// Via opts you can specify the network interface, source IP address, and hop limit.
// When some interfaces or source addresses fail and others send, the failures go only to the callback of
// WithMulticastInterfaceError, if set; without it, they are returned only when nothing was sent.
func (c *UDPConn) WriteMulticast(ctx context.Context, raddr *net.UDPAddr, buffer []byte, opts ...MulticastOption) error {
	opt := MulticastOptions{
		HopLimit: 1,
	}
	for _, o := range opts {
		o.applyMC(&opt)
	}
	type failure struct {
		iface *net.Interface
		err   error
	}
	var failures []failure
	callback := opt.InterfaceError
	if callback != nil {
		opt.InterfaceError = func(iface *net.Interface, err error) {
			failures = append(failures, failure{iface: iface, err: err})
		}
	}
	if err := c.validateMulticast(ctx, raddr, opt); err != nil {
		if ctxErr := udpWriteContextError(ctx); ctxErr != nil {
			return &requestnotsent.Error{Err: ctxErr}
		}
		return err
	}
	targets, err := discoverMulticastTargets(ctx, raddr, opt)
	if err != nil {
		if opt.IFaceMode == MulticastAllInterface {
			return fmt.Errorf("cannot write multicast to all interfaces: %w", err)
		}
		return err
	}
	if ctxErr := udpWriteContextError(ctx); ctxErr != nil {
		return &requestnotsent.Error{Err: ctxErr}
	}
	err = c.withWriteContext(ctx, func() error {
		return c.writeMulticast(ctx, raddr, buffer, opt, targets)
	})
	for _, f := range failures {
		callback(f.iface, f.err)
	}
	return err
}

// writeMulticastWithInterface sends from every source address of target. It
// reports whether one of them sent, also when it returns the errors of others.
func (c *UDPConn) writeMulticastWithInterface(ctx context.Context, raddr *net.UDPAddr, buffer []byte, opt MulticastOptions, target multicastTarget) (sent bool, _ error) {
	if target.err != nil {
		return false, target.err
	}
	var errs []error
	for _, source := range target.sources {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return sent, ctxErr
		}
		err := c.writeToAddr(target.iface, source, opt.HopLimit, raddr, buffer)
		if err != nil {
			if ctxErr := udpWriteContextError(ctx); ctxErr != nil {
				return sent, errors.Join(ctxErr, err)
			}
			errs = append(errs, err)
			continue
		}
		sent = true
	}
	if errs == nil {
		return sent, nil
	}
	if len(errs) == 1 {
		return sent, errs[0]
	}
	return sent, fmt.Errorf("%v", errs)
}

func (c *UDPConn) writeMulticastToAllInterfaces(ctx context.Context, raddr *net.UDPAddr, buffer []byte, opt MulticastOptions, targets []multicastTarget) error {
	var errs []error
	anySent := false
	for _, target := range targets {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		specificOpt := opt
		specificOpt.Iface = target.iface
		specificOpt.IFaceMode = MulticastSpecificInterface
		sent, err := c.writeMulticastWithInterface(ctx, raddr, buffer, specificOpt, target)
		anySent = anySent || sent
		if err != nil {
			if ctxErr := udpWriteContextError(ctx); ctxErr != nil {
				return errors.Join(ctxErr, err)
			}
			if opt.InterfaceError != nil {
				opt.InterfaceError(target.iface, err)
				continue
			}
			errs = append(errs, err)
		}
	}
	// An address that cannot send, such as a tentative IPv6 address, must not
	// fail the write that others have sent.
	if errs == nil || anySent {
		return nil
	}
	if len(errs) == 1 {
		return errs[0]
	}
	return fmt.Errorf("%v", errs)
}

func (c *UDPConn) validateMulticast(ctx context.Context, raddr *net.UDPAddr, opt MulticastOptions) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	if raddr == nil {
		return errors.New("cannot write multicast with context: invalid raddr")
	}
	if _, ok := c.packetConn.(*packetConnIPv4); ok && IsIPv6(raddr.IP) {
		return fmt.Errorf("cannot write multicast with context: invalid destination address(%v)", raddr.IP)
	}
	if opt.Source != nil && IsIPv6(*opt.Source) && !IsIPv6(raddr.IP) {
		return fmt.Errorf("cannot write multicast with context: invalid source address(%v) for destination(%v)", opt.Source, raddr.IP)
	}
	return nil
}

func (c *UDPConn) writeMulticast(ctx context.Context, raddr *net.UDPAddr, buffer []byte, opt MulticastOptions, targets []multicastTarget) error {
	switch opt.IFaceMode {
	case MulticastAllInterface:
		err := c.writeMulticastToAllInterfaces(ctx, raddr, buffer, opt, targets)
		if err != nil {
			return fmt.Errorf("cannot write multicast to all interfaces: %w", err)
		}
	case MulticastAnyInterface:
		err := c.writeToAddr(nil, opt.Source, opt.HopLimit, raddr, buffer)
		if err != nil {
			return fmt.Errorf("cannot write multicast to any: %w", err)
		}
	case MulticastSpecificInterface:
		if len(targets) == 0 {
			return errors.New("cannot write multicast to invalid interface: no target found")
		}
		sent, err := c.writeMulticastWithInterface(ctx, raddr, buffer, opt, targets[0])
		if err != nil {
			if ctxErr := udpWriteContextError(ctx); ctxErr != nil {
				return errors.Join(ctxErr, err)
			}
			if opt.InterfaceError != nil {
				opt.InterfaceError(opt.Iface, err)
				return nil
			}
			if sent {
				return nil
			}
			if opt.Iface == nil {
				return fmt.Errorf("cannot write multicast to invalid interface: %w", err)
			}
			return fmt.Errorf("cannot write multicast to %v: %w", opt.Iface.Name, err)
		}
	}
	return nil
}

func (c *UDPConn) writeTo(raddr *net.UDPAddr, cm *ControlMessage, buffer []byte) (int, error) {
	if !supportsOverrideRemoteAddr(c.connection) {
		// If the remote address is set, we can use it as the destination address
		// because the connection is already established.
		return c.connection.Write(buffer)
	}

	var cmb []byte
	if cm != nil && IsIPv6(raddr.IP) {
		m := &ipv6.ControlMessage{
			Src:     cm.Src,
			IfIndex: cm.IfIndex,
		}
		cmb = m.Marshal()
	} else if cm != nil {
		m := &ipv4.ControlMessage{
			Src:     cm.Src,
			IfIndex: cm.IfIndex,
		}
		cmb = m.Marshal()
	}

	// Write through the raw, dual-stack capable socket. This is the portable path:
	// it correctly sends e.g. to an IPv4 destination from a [::] (dual-stack) socket,
	// which ipv4.PacketConn.WriteTo rejects on macOS ("sendmsg: invalid argument").
	i, _, err := c.connection.WriteMsgUDP(buffer, cmb, raddr)
	return normalizeWriteMsgUDPResult(i, err, buffer)
}

var udpConnWriteTo = (*UDPConn).writeTo

func udpWriteContextError(ctx context.Context) error {
	return writecontext.Error(ctx)
}

func (c *UDPConn) withWriteContext(ctx context.Context, write func() error) (err error) {
	c.writeOnce.Do(func() {
		c.writeGate = make(chan struct{}, 1)
	})
	select {
	case c.writeGate <- struct{}{}:
		defer func() { <-c.writeGate }()
	case <-ctx.Done():
		return &requestnotsent.Error{Err: udpWriteContextError(ctx)}
	}
	if err := udpWriteContextError(ctx); err != nil {
		return &requestnotsent.Error{Err: err}
	}
	if err := writecontext.CancelRequested(ctx); err != nil {
		// The exchange ended while the write waited for its turn.
		return &requestnotsent.Error{Err: err}
	}
	if ctx.Done() == nil {
		return write()
	}
	return withUDPWriteDeadline(ctx, c.connection.SetWriteDeadline, c.closed.Load, write)
}

func withUDPWriteDeadline(ctx context.Context, setDeadline func(time.Time) error, isClosed func() bool, write func() error) (err error) {
	deadline, _ := ctx.Deadline()
	if deadlineErr := setDeadline(deadline); deadlineErr != nil {
		return errors.Join(udpWriteContextError(ctx), fmt.Errorf("cannot set UDP write deadline: %w", deadlineErr))
	}
	interrupted := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() {
		interrupted <- setDeadline(time.Now())
	})
	defer func() {
		if !stop() {
			if deadlineErr := <-interrupted; deadlineErr != nil && !isClosed() {
				err = errors.Join(err, fmt.Errorf("cannot interrupt UDP write: %w", deadlineErr))
			}
		}
		if deadlineErr := setDeadline(time.Time{}); deadlineErr != nil && !isClosed() {
			err = errors.Join(err, fmt.Errorf("cannot clear UDP write deadline: %w", deadlineErr))
		}
	}()
	err = write()
	if ctxErr := udpWriteContextError(ctx); ctxErr != nil && err != nil {
		return errors.Join(ctxErr, err)
	}
	return err
}

type UDPWriteCfg struct {
	Ctx            context.Context
	RemoteAddr     *net.UDPAddr
	ControlMessage *ControlMessage
}

func (c *UDPWriteCfg) ApplyWrite(cfg *UDPWriteCfg) {
	if c.Ctx != nil {
		cfg.Ctx = c.Ctx
	}
	if c.RemoteAddr != nil {
		cfg.RemoteAddr = c.RemoteAddr
	}
	if c.ControlMessage != nil {
		cfg.ControlMessage = c.ControlMessage
	}
}

type UDPWriteOption interface {
	ApplyWrite(cfg *UDPWriteCfg)
}

type (
	UDPWriteApplyFunc func(cfg *UDPWriteCfg)
	UDPReadApplyFunc  func(cfg *UDPReadCfg)
)

type ReadWriteOptionHandler[F UDPWriteApplyFunc | UDPReadApplyFunc] struct {
	Func F
}

func (o ReadWriteOptionHandler[F]) ApplyWrite(cfg *UDPWriteCfg) {
	switch f := any(o.Func).(type) {
	case UDPWriteApplyFunc:
		f(cfg)
	default:
		panic(fmt.Errorf("invalid option handler %T for UDP Write", o.Func))
	}
}

func (o ReadWriteOptionHandler[F]) ApplyRead(cfg *UDPReadCfg) {
	switch f := any(o.Func).(type) {
	case UDPReadApplyFunc:
		f(cfg)
	default:
		panic(fmt.Errorf("invalid option handler %T for UDP Read", o.Func))
	}
}

func writeOptionFunc(f UDPWriteApplyFunc) ReadWriteOptionHandler[UDPWriteApplyFunc] {
	return ReadWriteOptionHandler[UDPWriteApplyFunc]{
		Func: f,
	}
}

type ContextOption struct {
	Ctx context.Context
}

func (o ContextOption) ApplyWrite(cfg *UDPWriteCfg) {
	if o.Ctx != nil {
		cfg.Ctx = o.Ctx
	}
}

// WithContext sets the context of operation.
func WithContext(ctx context.Context) ContextOption {
	return ContextOption{Ctx: ctx}
}

func (o ContextOption) ApplyRead(cfg *UDPReadCfg) {
	if o.Ctx != nil {
		cfg.Ctx = o.Ctx
	}
}

// WithRemoteAddr sets the remote address to packet.
func WithRemoteAddr(raddr *net.UDPAddr) UDPWriteOption {
	return writeOptionFunc(func(cfg *UDPWriteCfg) {
		cfg.RemoteAddr = raddr
	})
}

// WithControlMessage sets the control message to packet.
func WithControlMessage(cm *ControlMessage) UDPWriteOption {
	return writeOptionFunc(func(cfg *UDPWriteCfg) {
		cfg.ControlMessage = cm
	})
}

// WriteWithContext writes data with context.
func (c *UDPConn) writeWithCfg(buffer []byte, cfg UDPWriteCfg) error {
	if cfg.RemoteAddr == nil {
		return errors.New("cannot write with context: invalid raddr")
	}
	if cfg.Ctx == nil {
		return errors.New("cannot write with context: nil context")
	}
	select {
	case <-cfg.Ctx.Done():
		return &requestnotsent.Error{Err: udpWriteContextError(cfg.Ctx)}
	default:
	}
	if c.closed.Load() {
		return ErrConnectionIsClosed
	}
	return c.withWriteContext(cfg.Ctx, func() error {
		write := func() error {
			n, err := udpConnWriteTo(c, cfg.RemoteAddr, cfg.ControlMessage, buffer)
			if err != nil {
				return err
			}
			if n != len(buffer) {
				return ErrWriteInterrupted
			}
			return nil
		}
		err := write()
		if !isRetriableDatagramWriteError(err) {
			return err
		}
		// A write on a connected socket that has an ICMP error pending fails
		// with it and sends nothing; the error is cleared (Linux and the BSDs
		// consume the pending socket error), so the retry sends the datagram
		// once. Without a pending error, as for a missing route or a datagram
		// that is too large, the retry fails the same way and nothing was
		// sent either. So it does when one more ICMP error came in between.
		if ctxErr := udpWriteContextError(cfg.Ctx); ctxErr != nil {
			return &requestnotsent.Error{Err: errors.Join(ctxErr, err)}
		}
		return retriedDatagramWriteError(write(), len(buffer))
	})
}

// WriteWithOptions writes data with options. Via opts you can specify the remote address and control message.
func (c *UDPConn) WriteWithOptions(buffer []byte, opts ...UDPWriteOption) error {
	cfg := UDPWriteCfg{
		Ctx: context.Background(),
	}
	addr := c.RemoteAddr()
	if addr != nil {
		if remoteAddr, ok := addr.(*net.UDPAddr); ok {
			cfg.RemoteAddr = remoteAddr
		}
	}
	for _, o := range opts {
		o.ApplyWrite(&cfg)
	}
	return c.writeWithCfg(buffer, cfg)
}

// WriteWithContext writes data with context.
func (c *UDPConn) WriteWithContext(ctx context.Context, raddr *net.UDPAddr, buffer []byte) error {
	return c.WriteWithOptions(buffer, WithContext(ctx), WithRemoteAddr(raddr))
}

type UDPReadCfg struct {
	Ctx            context.Context
	RemoteAddr     **net.UDPAddr
	ControlMessage **ControlMessage
}

func (c *UDPReadCfg) ApplyRead(cfg *UDPReadCfg) {
	if c.Ctx != nil {
		cfg.Ctx = c.Ctx
	}
	if c.RemoteAddr != nil {
		cfg.RemoteAddr = c.RemoteAddr
	}
	if c.ControlMessage != nil {
		cfg.ControlMessage = c.ControlMessage
	}
}

type UDPReadOption interface {
	ApplyRead(cfg *UDPReadCfg)
}

func readOptionFunc(f UDPReadApplyFunc) UDPReadOption {
	return ReadWriteOptionHandler[UDPReadApplyFunc]{
		Func: f,
	}
}

// WithGetRemoteAddr fills the remote address when reading succeeds.
func WithGetRemoteAddr(raddr **net.UDPAddr) UDPReadOption {
	return readOptionFunc(func(cfg *UDPReadCfg) {
		cfg.RemoteAddr = raddr
	})
}

// WithGetControlMessage fills the control message when reading succeeds.
func WithGetControlMessage(cm **ControlMessage) UDPReadOption {
	return readOptionFunc(func(cfg *UDPReadCfg) {
		cfg.ControlMessage = cm
	})
}

func (c *UDPConn) readWithCfg(buffer []byte, cfg UDPReadCfg) (int, error) {
	select {
	case <-cfg.Ctx.Done():
		return -1, cfg.Ctx.Err()
	default:
	}
	if c.closed.Load() {
		return -1, ErrConnectionIsClosed
	}
	var n int
	var cm *ControlMessage
	var srcAddr net.Addr
	err := readDatagram(cfg.Ctx, func() (err error) {
		n, cm, srcAddr, err = c.packetConn.ReadFrom(buffer)
		return err
	})
	if err != nil {
		return -1, fmt.Errorf("cannot read from udp connection: %w", err)
	}
	if udpAdrr, ok := srcAddr.(*net.UDPAddr); ok {
		if cfg.RemoteAddr != nil {
			*cfg.RemoteAddr = udpAdrr
		}
		if cfg.ControlMessage != nil {
			*cfg.ControlMessage = cm
		}
		return n, nil
	}
	return -1, fmt.Errorf("cannot read from udp connection: invalid srcAddr type %T", srcAddr)
}

// ReadWithOptions reads packet with options. Via opts you can get also the remote address and control message.
func (c *UDPConn) ReadWithOptions(buffer []byte, opts ...UDPReadOption) (int, error) {
	cfg := UDPReadCfg{
		Ctx: context.Background(),
	}
	for _, o := range opts {
		o.ApplyRead(&cfg)
	}
	return c.readWithCfg(buffer, cfg)
}

// ReadWithContext reads packet with context.
func (c *UDPConn) ReadWithContext(ctx context.Context, buffer []byte) (int, *net.UDPAddr, error) {
	var remoteAddr *net.UDPAddr
	n, err := c.ReadWithOptions(buffer, WithContext(ctx), WithGetRemoteAddr(&remoteAddr))
	if err != nil {
		return -1, nil, err
	}
	return n, remoteAddr, err
}

// SetMulticastLoopback sets whether transmitted multicast packets
// should be copied and send back to the originator.
func (c *UDPConn) SetMulticastLoopback(on bool) error {
	return c.packetConn.SetMulticastLoopback(on)
}

// JoinGroup joins the group address group on the interface ifi.
// By default all sources that can cast data to group are accepted.
// It's possible to mute and unmute data transmission from a specific
// source by using ExcludeSourceSpecificGroup and
// IncludeSourceSpecificGroup.
// JoinGroup uses the system assigned multicast interface when ifi is
// nil, although this is not recommended because the assignment
// depends on platforms and sometimes it might require routing
// configuration.
func (c *UDPConn) JoinGroup(ifi *net.Interface, group net.Addr) error {
	c.groupsMu.Lock()
	defer c.groupsMu.Unlock()
	if err := c.packetConn.JoinGroup(ifi, group); err != nil {
		return err
	}
	m := newGroupMembership(ifi, group)
	if _, ok := c.joined[m]; !ok {
		if c.joined == nil {
			c.joined = make(map[groupMembership]struct{})
		}
		c.joined[m] = struct{}{}
		c.joinedGroups.Store(int32(len(c.joined))) //nolint:gosec // bounded by the memberships the system allows
	}
	return nil
}

// LeaveGroup leaves the group address group on the interface ifi
// regardless of whether the group is any-source group or source-specific group.
func (c *UDPConn) LeaveGroup(ifi *net.Interface, group net.Addr) error {
	c.groupsMu.Lock()
	defer c.groupsMu.Unlock()
	if err := c.packetConn.LeaveGroup(ifi, group); err != nil {
		return err
	}
	delete(c.joined, newGroupMembership(ifi, group))
	c.joinedGroups.Store(int32(len(c.joined))) //nolint:gosec // bounded by the memberships the system allows
	return nil
}

// groupMembership identifies a group joined on an interface.
type groupMembership struct {
	ifIndex int
	group   string
}

func newGroupMembership(ifi *net.Interface, group net.Addr) groupMembership {
	m := groupMembership{group: group.String()}
	if ifi != nil {
		m.ifIndex = ifi.Index
	}
	switch g := group.(type) {
	case *net.UDPAddr:
		m.group = g.IP.String()
	case *net.IPAddr:
		m.group = g.IP.String()
	}
	return m
}

// HasJoinedGroups reports whether c has joined a multicast group by JoinGroup
// that it has not left. It counts only JoinGroup and LeaveGroup called on c,
// not groups joined through NetConn or another wrapper of the socket. A
// membership is counted by the group and the index of ifi (0 for a nil ifi),
// so a group joined by JoinGroup(nil, g) keeps counting until
// LeaveGroup(nil, g), even after LeaveGroup(ifi, g) with the interface the
// system chose has left it.
func (c *UDPConn) HasJoinedGroups() bool {
	return c.joinedGroups.Load() > 0
}

// NetConn returns the underlying connection that is wrapped by c. The Conn returned is shared by all invocations of NetConn, so do not modify it.
func (c *UDPConn) NetConn() net.Conn {
	return c.connection
}
