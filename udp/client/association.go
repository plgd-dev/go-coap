package client

import (
	"net"
	"strconv"
	"sync/atomic"
)

var associationIDs atomic.Uint64

// associationAddr identifies the security association of a connection with
// WithAssociationPeerIdentity. BlockWise and Observe matching record and
// compare it instead of the peer's address, which a DTLS Connection ID record
// can change while the association stays the same. Each connection has its own
// value. Replies on another connection already never match, as Block-wise and
// Observe state is kept per connection; a distinct value keeps them apart even
// should that state ever be shared.
type associationAddr struct {
	id uint64
}

func newAssociationAddr() *associationAddr {
	return &associationAddr{id: associationIDs.Add(1)}
}

func (a *associationAddr) Network() string { return "dtls" }

func (a *associationAddr) String() string {
	return "dtls-association#" + strconv.FormatUint(a.id, 10)
}

// peerEndpoint returns the peer identity that BlockWise and Observe matching
// record for an exchange and compare with the source of its replies: the
// association with WithAssociationPeerIdentity, otherwise the current remote
// address. RemoteAddr always returns the current address.
func (cc *Conn) peerEndpoint() net.Addr {
	if cc.association != nil {
		return cc.association
	}
	return cc.RemoteAddr()
}
