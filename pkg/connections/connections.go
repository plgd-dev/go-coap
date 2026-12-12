package connections

import (
	"context"
	"fmt"
	"net"
	"reflect"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
)

type Connections struct {
	data *sync.Map
}

func New() *Connections {
	return &Connections{
		data: &sync.Map{},
	}
}

// Connection is a connection tracked by Connections. A Connection is tracked by
// its identity, so implementations should be comparable values, typically
// pointers: then each connection is tracked on its own even when it shares its
// remote address with another one. A Connection whose dynamic value is not
// comparable is tracked by its remote address instead: storing it replaces any
// other non-comparable connection tracked for that address, and deleting any of
// them stops tracking the address.
type Connection interface {
	Context() context.Context
	CheckExpirations(now time.Time)
	Close() error
	RemoteAddr() net.Addr
}

type monitored struct {
	Connection
	checking atomic.Bool
}

// remoteAddrKey keys a connection whose dynamic value is not comparable.
type remoteAddrKey string

// key returns the key that tracks conn: conn itself when its dynamic value is
// comparable, otherwise its remote address. A non-comparable map key would
// panic.
func key(conn Connection) interface{} {
	if reflect.ValueOf(conn).Comparable() {
		return conn
	}
	return remoteAddrKey(conn.RemoteAddr().String())
}

// Store tracks conn independently from other connections with the same remote
// address; see Connection. Storing a tracked comparable connection again keeps
// its current state, such as a check in progress.
func (c *Connections) Store(conn Connection) {
	k := key(conn)
	m := &monitored{Connection: conn}
	if _, ok := k.(remoteAddrKey); ok {
		// Another connection may hold the key: the newest one wins.
		c.data.Store(k, m)
		return
	}
	c.data.LoadOrStore(k, m)
}

func (c *Connections) length() int {
	var l int
	c.data.Range(func(_, _ interface{}) bool {
		l++
		return true
	})
	return l
}

func (c *Connections) copyConnections() []*monitored {
	m := make([]*monitored, 0, c.length())
	c.data.Range(func(_, value interface{}) bool {
		con, ok := value.(*monitored)
		if !ok {
			panic(fmt.Errorf("invalid type %T in connections map", con))
		}
		m = append(m, con)
		return true
	})
	return m
}

// CheckExpirations schedules each connection's check independently, so a check
// blocked on its peer cannot prevent checks for other connections.
func (c *Connections) CheckExpirations(now time.Time) {
	for _, cc := range c.copyConnections() {
		select {
		case <-cc.Context().Done():
			continue
		default:
		}
		if !cc.checking.CompareAndSwap(false, true) {
			continue
		}
		go func(cc *monitored) {
			defer cc.checking.Store(false)
			cc.CheckExpirations(now)
		}(cc)
	}
}

func (c *Connections) Close() {
	for _, cc := range c.copyConnections() {
		_ = cc.Close()
	}
}

// Delete stops tracking conn. It removes only conn itself, not another
// connection with the same remote address (unless conn is not comparable; see
// Connection). Deleting a connection that is not tracked does nothing.
func (c *Connections) Delete(conn Connection) {
	c.data.Delete(key(conn))
}
