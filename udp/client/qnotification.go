package client

import (
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/shrink"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
)

const (
	// qNotificationNonLimit bounds the records of non-confirmable
	// notifications of a connection.
	qNotificationNonLimit = 4096
	// qNotificationConLimit bounds the records of confirmable notifications of
	// a connection. These records are neither counted in nor limited by the
	// process budget of the non-confirmable ones
	// (qBlockRetainedNotificationMIDs, qBlockMetadataLimit): a record lives
	// only as long as its exchange, and every live exchange already holds far
	// more state than its record, a goroutine sending it or waiting for an
	// NSTART slot (RFC 7252 section 4.7) and, once sent, a retransmission
	// entry with a copy of the message. The exchanges are bounded per
	// connection by its Q-Block2 transfer slots, its asynchronous sends and
	// the application's own writers, so the records are too. Charging them to
	// the process budget would let a peer with many connections starve the
	// confirmable notifications, and so the Reset-based cancellation, of every
	// other connection, or use up the room for the records of their
	// non-confirmable ones. This limit is reached only if something else is
	// wrong.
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
	// expires is when the record of a non-confirmable notification expires.
	// The record of a confirmable one does not expire by time: it lives as
	// long as its exchange, however long the configured retransmissions
	// take, because a Reset to it MUST remove the observer (RFC 7641
	// section 4.5).
	expires time.Time
	seq     uint64
	// observation is the registration the notification was sent for (see
	// blockwise.QBlockObservationOf), or the zero value if the engine did not
	// tell. A Reset to the notification cancels only that registration, so
	// that a payload of an earlier registration recorded after a newer one
	// with the same token arrived cannot end the newer one.
	observation blockwise.QBlockObservation
}

type qNotificationTokenState struct {
	// observe is the newest Observe value of the notifications recorded.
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
	// earliest is a time before which no record expires. remove does not
	// update it, so it may be earlier than needed, which at worst costs a
	// forced sweep that finds nothing; the sweep then recomputes it.
	earliest time.Time
	// byMIDDeleted and byTokenDeleted count the deletions for shrink.Delete.
	byMIDDeleted, byTokenDeleted int
}

func (r *qNotificationRecords) len() int {
	return len(r.byMID)
}

func (r *qNotificationRecords) remove(mid int32) (qNotificationRecord, bool) {
	record, ok := r.byMID[mid]
	if !ok {
		return record, false
	}
	shrink.Delete(&r.byMID, mid, &r.byMIDDeleted)
	if record.confirmable {
		r.conCount--
	} else {
		r.nonCount--
		qBlockRetainedNotificationMIDs.Add(-1)
	}
	key := string(record.token)
	state := r.byToken[key]
	state.count--
	if state.count <= 0 {
		shrink.Delete(&r.byToken, key, &r.byTokenDeleted)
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

// removeObservation removes the records of the notifications sent on token
// for the registration observation. The records of another registration with
// the same token are kept.
func (r *qNotificationRecords) removeObservation(token message.Token, observation blockwise.QBlockObservation) {
	// The records are indexed by message ID only; byToken just lets a token
	// without records skip the scan.
	if _, ok := r.byToken[string(token)]; !ok {
		return
	}
	for mid, record := range r.byMID {
		if string(record.token) == string(token) && record.observation == observation {
			r.remove(mid)
		}
	}
}

func (r *qNotificationRecords) clear() {
	qBlockRetainedNotificationMIDs.Add(-int64(r.nonCount))
	// seq is kept, so that a forget function of a cleared record cannot
	// remove a later one.
	*r = qNotificationRecords{seq: r.seq}
}

// sweep removes the expired records of non-confirmable notifications. It
// scans them at most once per qNotificationSweepInterval, so that a busy
// connection does not scan them for every notification; a record may thus
// outlive its expiry by up to that interval, which only delays the reuse of
// its room. When full is set, there is no room for a record, and the records
// are scanned as soon as one may have expired.
func (r *qNotificationRecords) sweep(now time.Time, full bool) {
	if r.nonCount == 0 {
		return
	}
	if now.Before(r.nextSweep) && (!full || now.Before(r.earliest)) {
		return
	}
	r.nextSweep = now.Add(qNotificationSweepInterval)
	var earliest time.Time
	for mid, record := range r.byMID {
		if record.confirmable {
			continue
		}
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

// observeNewer reports whether the Observe value a is newer than b, by the
// serial number arithmetic of RFC 7641 section 3.4 over 24-bit values; the
// Observe option holds at most 3 bytes (RFC 7641 section 2), so higher bits
// are ignored.
func observeNewer(a, b uint32) bool {
	a, b = a&message.MaxObserve, b&message.MaxObserve
	return (a > b && a-b < 1<<23) || (a < b && b-a > 1<<23)
}

// dropSupersededBodies removes the records of the non-confirmable payloads
// of the earlier bodies of token once a body with a newer Observe value is
// sent: all the payloads of a body carry the same Observe value (RFC 9177
// section 4.5), so a newer value starts a newer body. A Reset to a
// non-confirmable notification may be treated as lost (RFC 7641 section 4.5),
// and the records of a superseded body would only take the room of the
// latest one. A payload of an older body sent late removes nothing. The
// records of confirmable payloads are kept until their exchanges end.
func (r *qNotificationRecords) dropSupersededBodies(token message.Token, observe uint32) {
	state, ok := r.byToken[string(token)]
	if !ok || !observeNewer(observe, state.observe) {
		return
	}
	for mid, record := range r.byMID {
		if !record.confirmable && string(record.token) == string(token) && observeNewer(observe, record.observe) {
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
			return false, blockwise.ErrQBlockTooLarge
		}
		// Not charged to the process budget; see qNotificationConLimit.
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
	if reserved, err := r.reserve(confirmable, now); !reserved {
		return 0, false, err
	}
	if r.byMID == nil {
		r.byMID = make(map[int32]qNotificationRecord)
		r.byToken = make(map[string]qNotificationTokenState)
	}
	r.seq++
	record := qNotificationRecord{
		token:       append(message.Token(nil), token...),
		observe:     observe,
		confirmable: confirmable,
		seq:         r.seq,
		observation: blockwise.QBlockObservationOf(msg.Context()),
	}
	if !confirmable {
		record.expires = now.Add(ExchangeLifetime)
		if r.earliest.IsZero() || record.expires.Before(r.earliest) {
			r.earliest = record.expires
		}
	}
	r.byMID[msg.MessageID()] = record
	state, ok := r.byToken[string(token)]
	if !ok || observeNewer(observe, state.observe) {
		state.observe = observe
	}
	state.count++
	r.byToken[string(token)] = state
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
// apart from the Q-Block exchange tokens. Such a record expires after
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
// sent. Its record does not expire by time but lives as long as its
// exchange, however long the configured retransmissions take.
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
	if exists && (record.confirmable || record.expires.After(time.Now())) && msg.Type() == message.Reset && cc.blockWise != nil &&
		cc.cancelQNotificationObservation(record) {
		cc.forgetQNotificationsOf(record)
	}
}

// forgetQNotificationsOf forgets the records of the notifications of the
// observation that record was sent for, once it is canceled. A record that
// knows its registration forgets only the records of that registration: a
// newer registration with the same token (RFC 7641 section 4.1) may have
// recorded a notification since the cancellation, and a Reset to it must
// still end the newer registration (RFC 7641 section 4.5). A record that does
// not know its registration forgets the records of its token, including those
// of a registration known to them: its Reset canceled whatever registration
// its token then had (CancelQBlockObservation), so a newer registration with
// the token is gone as well, and keeping its records would only hold room
// until they expire or their exchanges end, as a Reset to them would cancel
// nothing.
func (cc *Conn) forgetQNotificationsOf(record qNotificationRecord) {
	if record.observation.IsZero() {
		cc.forgetQNotificationToken(record.token)
		return
	}
	cc.qRoutesMu.Lock()
	defer cc.qRoutesMu.Unlock()
	cc.qNotifications.removeObservation(record.token, record.observation)
}

// cancelQNotificationObservation cancels the observation that the
// notification of record was sent for, and reports whether it did. A record
// that knows its registration cancels it only while it is still the
// registration of its token: a Reset to a notification of an earlier
// registration then leaves a newer one, and the records of its notifications,
// alone. A record that does not know its registration cancels the
// observation of its token.
func (cc *Conn) cancelQNotificationObservation(record qNotificationRecord) bool {
	if !record.observation.IsZero() {
		return cc.blockWise.CancelQBlockObservationOf(record.observation)
	}
	cc.blockWise.CancelQBlockObservation(record.token, cc.peerEndpoint())
	return true
}
