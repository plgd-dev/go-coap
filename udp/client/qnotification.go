package client

import (
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
)

const (
	// qNotificationNonLimit bounds the records of non-confirmable
	// notifications of a connection.
	qNotificationNonLimit = 4096
	// qNotificationConLimit bounds the records of confirmable notifications
	// of a connection. A record of a confirmable notification lives only as
	// long as its exchange, so the records are bounded by the confirmable
	// notifications in flight (NSTART, RFC 7252 section 4.7) and this limit
	// is reached only if something else is wrong.
	qNotificationConLimit = 4096
	// qNotificationSweepInterval is how often the records are scanned for
	// expired ones while there is room for more.
	qNotificationSweepInterval = time.Minute
)

// qNotificationRecord is the record of a Q-Block2 notification payload sent
// with a message ID, kept so that a Reset to it cancels the observation.
type qNotificationRecord struct {
	token       message.Token
	observe     uint32
	confirmable bool
	expires     time.Time
	seq         uint64
}

type qNotificationTokenState struct {
	// observe is the Observe value of the latest notification recorded.
	observe uint32
	count   int
}

// qNotificationRecords holds the records of the Q-Block2 notifications of a
// connection. It is guarded by Conn.qRoutesMu.
type qNotificationRecords struct {
	byMID     map[int32]qNotificationRecord
	byToken   map[string]qNotificationTokenState
	nonCount  int
	conCount  int
	seq       uint64
	nextSweep time.Time
	// earliest is a time before which no record expires.
	earliest time.Time
}

func (r *qNotificationRecords) len() int {
	return len(r.byMID)
}

func (r *qNotificationRecords) remove(mid int32) (qNotificationRecord, bool) {
	record, ok := r.byMID[mid]
	if !ok {
		return record, false
	}
	delete(r.byMID, mid)
	if record.confirmable {
		r.conCount--
	} else {
		r.nonCount--
	}
	qBlockRetainedNotificationMIDs.Add(-1)
	key := string(record.token)
	state := r.byToken[key]
	state.count--
	if state.count <= 0 {
		delete(r.byToken, key)
	} else {
		r.byToken[key] = state
	}
	if len(r.byMID) == 0 {
		r.byMID = nil
		r.byToken = nil
	}
	return record, true
}

// removeIf removes the record of mid if it is still the one added as seq.
func (r *qNotificationRecords) removeIf(mid int32, seq uint64) {
	if record, ok := r.byMID[mid]; ok && record.seq == seq {
		r.remove(mid)
	}
}

func (r *qNotificationRecords) removeToken(token message.Token) {
	if _, ok := r.byToken[string(token)]; !ok {
		return
	}
	for mid, record := range r.byMID {
		if string(record.token) == string(token) {
			r.remove(mid)
		}
	}
}

func (r *qNotificationRecords) clear() {
	qBlockRetainedNotificationMIDs.Add(-int64(len(r.byMID)))
	// seq is kept, so that a forget function of a cleared record cannot
	// remove a later one.
	*r = qNotificationRecords{seq: r.seq}
}

// sweep removes the expired records. It scans them at most once per
// qNotificationSweepInterval, so that a busy connection does not scan them for
// every notification, unless full is set, when there is no room for a record:
// then it scans them as soon as one may have expired.
func (r *qNotificationRecords) sweep(now time.Time, full bool) {
	if len(r.byMID) == 0 {
		return
	}
	if now.Before(r.nextSweep) && (!full || now.Before(r.earliest)) {
		return
	}
	r.nextSweep = now.Add(qNotificationSweepInterval)
	var earliest time.Time
	for mid, record := range r.byMID {
		if !record.expires.After(now) {
			r.remove(mid)
			continue
		}
		if earliest.IsZero() || record.expires.Before(earliest) {
			earliest = record.expires
		}
	}
	r.earliest = earliest
}

// dropSupersededBodies removes the records of the non-confirmable payloads
// of the earlier bodies of token once a body with another Observe value is
// sent: all the payloads of a body carry the same Observe value (RFC 9177
// section 4.5), so a new value starts a new body. A Reset to a
// non-confirmable notification may be treated as lost (RFC 7641 section 4.5),
// and the records of a superseded body would only take the room of the
// latest one. The records of confirmable payloads are kept until their
// exchanges end.
func (r *qNotificationRecords) dropSupersededBodies(token message.Token, observe uint32) {
	state, ok := r.byToken[string(token)]
	if !ok || state.observe == observe {
		return
	}
	for mid, record := range r.byMID {
		if !record.confirmable && record.observe != observe && string(record.token) == string(token) {
			r.remove(mid)
		}
	}
	if state, ok = r.byToken[string(token)]; ok {
		state.observe = observe
		r.byToken[string(token)] = state
	}
}

// reserve takes room for a record of a confirmable or a non-confirmable
// notification. It reports whether there is room; a confirmable notification
// without room is an error, so that it is not sent.
func (r *qNotificationRecords) reserve(confirmable bool, now time.Time) (bool, error) {
	if confirmable {
		if r.conCount >= qNotificationConLimit {
			r.sweep(now, true)
		}
		if r.conCount >= qNotificationConLimit {
			return false, blockwise.ErrQBlockTooLarge
		}
		// A record of a confirmable notification is short-lived and bounded
		// per connection, so it is kept even beyond the process budget.
		qBlockRetainedNotificationMIDs.Add(1)
		r.conCount++
		return true, nil
	}
	if r.nonCount >= qNotificationNonLimit || qBlockRetainedNotificationMIDs.Load() >= qBlockMetadataLimit {
		r.sweep(now, true)
	}
	if r.nonCount >= qNotificationNonLimit || !reserveQBlockMetadata(&qBlockRetainedNotificationMIDs) {
		return false, nil
	}
	r.nonCount++
	return true, nil
}

// add records msg. It reports whether msg is recorded; a confirmable
// notification that cannot be recorded is an error, so that it is not sent.
func (r *qNotificationRecords) add(msg *pool.Message, now time.Time) (uint64, bool, error) {
	// isQNotification checked that msg has an Observe option.
	observe, _ := msg.Observe()
	token := msg.Token()
	confirmable := msg.Type() == message.Confirmable
	r.dropSupersededBodies(token, observe)
	r.sweep(now, false)
	if ok, err := r.reserve(confirmable, now); !ok {
		return 0, false, err
	}
	if r.byMID == nil {
		r.byMID = make(map[int32]qNotificationRecord)
		r.byToken = make(map[string]qNotificationTokenState)
	}
	r.seq++
	expires := now.Add(ExchangeLifetime)
	r.byMID[msg.MessageID()] = qNotificationRecord{
		token:       append(message.Token(nil), token...),
		observe:     observe,
		confirmable: confirmable,
		expires:     expires,
		seq:         r.seq,
	}
	state := r.byToken[string(token)]
	state.observe = observe
	state.count++
	r.byToken[string(token)] = state
	if r.earliest.IsZero() || expires.Before(r.earliest) {
		r.earliest = expires
	}
	return r.seq, true, nil
}

func isQNotification(msg *pool.Message) bool {
	return msg.HasOption(message.Observe) && msg.HasOption(message.QBlock2) &&
		msg.Code() >= codes.Created && msg.Type() != message.Acknowledgement
}

func noQNotificationRecord() {
	// no record to forget
}

// rememberQNotification records the message ID of an outgoing Q-Block2
// notification payload, so that a Reset to it cancels the Q-Block
// observation (RFC 7641 section 4.5, RFC 9177 section 4.4). It returns a
// function that forgets the record: the caller calls it when the
// notification is not sent and, for a confirmable notification, when its
// exchange ends (RFC 7252 section 4.2), after which a Reset no longer matches
// it.
//
// A connection keeps at most qNotificationNonLimit records of
// non-confirmable notifications, and the process at most qBlockMetadataLimit,
// apart from the Q-Block exchange tokens. A record expires after
// EXCHANGE_LIFETIME (RFC 7252 section 4.8.2), which covers the MAX_RTT within
// which a Reset can arrive; the library uses the default transmission
// parameters for it, as for its other message ID records. A non-confirmable
// notification that cannot be recorded is still sent, rather than failing the
// notifications of every observer once one peer has used the budget: a server
// may treat a Reset to a non-confirmable notification as lost (RFC 7641
// section 4.5), and the client can still deregister with Observe 1 (RFC 7641
// section 3.6). An application that wants prompt cancellation sends some
// notifications as confirmable, at least one every 24 hours (RFC 7641 section
// 4.5). A confirmable notification is always recorded, because a Reset to it
// MUST remove the observer (RFC 7641 section 4.5); if it cannot be, it is not
// sent.
func (cc *Conn) rememberQNotification(msg *pool.Message) (func(), error) {
	if !cc.qBlockAllowed() {
		return noQNotificationRecord, nil
	}
	cc.qRoutesMu.Lock()
	defer cc.qRoutesMu.Unlock()
	if err := cc.Context().Err(); err != nil {
		return noQNotificationRecord, err
	}
	mid := msg.MessageID()
	cc.qNotifications.remove(mid)
	if !isQNotification(msg) {
		return noQNotificationRecord, nil
	}
	seq, ok, err := cc.qNotifications.add(msg, time.Now())
	if err != nil || !ok {
		return noQNotificationRecord, err
	}
	return func() {
		cc.qRoutesMu.Lock()
		defer cc.qRoutesMu.Unlock()
		cc.qNotifications.removeIf(mid, seq)
	}, nil
}

func (cc *Conn) sweepQNotifications(now time.Time) {
	cc.qRoutesMu.Lock()
	defer cc.qRoutesMu.Unlock()
	cc.qNotifications.sweep(now, false)
}

func (cc *Conn) forgetQNotificationToken(token message.Token) {
	cc.qRoutesMu.Lock()
	defer cc.qRoutesMu.Unlock()
	cc.qNotifications.removeToken(token)
}

func (cc *Conn) handleQNotificationAcknowledgement(msg *pool.Message) {
	if msg.Type() != message.Reset && msg.Type() != message.Acknowledgement {
		return
	}
	cc.qRoutesMu.Lock()
	record, exists := cc.qNotifications.remove(msg.MessageID())
	cc.qRoutesMu.Unlock()
	if exists && record.expires.After(time.Now()) && msg.Type() == message.Reset && cc.blockWise != nil {
		cc.blockWise.CancelQBlockObservation(record.token, cc.RemoteAddr())
		cc.forgetQNotificationToken(record.token)
	}
}
