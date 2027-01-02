package qblock

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/deregistration"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/observation"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	pkgMath "github.com/plgd-dev/go-coap/v3/pkg/math"
)

// DoQBlock2 requests a body burst, acknowledges complete payload sets, and
// requests only missing NUMs using repeated Q-Block2 options.
func (b *Engine[C]) DoQBlock2(req *pool.Message, szx SZX,
	_ func(*pool.Message) (*pool.Message, error),
) (*pool.Message, error) {
	transport, ok := any(b.cc).(Transport)
	if !ok {
		return nil, errors.New("Q-Block burst transport is unavailable")
	}
	exchange, err := transport.OpenQBlockExchange(req.Context(), req.Token())
	if err != nil {
		return nil, err
	}
	defer exchange.Close()
	// Decide on the request of the caller: the clone below keeps the body
	// only of a FETCH.
	repeatable := repeatableRequest(req)
	if req.HasOption(message.RequestTag) {
		return b.receiveQBlock2(req, szx, exchange, nil, repeatable)
	}
	request := b.cloneMessage(req)
	defer b.cc.ReleaseMessage(request)
	if req.Code() == codes.FETCH {
		if copyErr := copyRequestBody(req, request); copyErr != nil {
			return nil, copyErr
		}
	}
	tag, err := message.GetToken()
	if err != nil {
		return nil, err
	}
	if err := request.SetRequestTag(tag); err != nil {
		return nil, err
	}
	return b.receiveQBlock2(request, szx, exchange, nil, repeatable)
}

type q2BodyReceiver[C Client] struct {
	b                        *Engine[C]
	req                      *pool.Message
	exchange                 Exchange
	szx, maxSZX              SZX
	assembly                 *Assembly
	etag                     []byte
	continued                int64
	partialExpires           time.Time
	receiveDeadline          time.Time
	keepReceiveDeadline      bool
	retries                  int
	requestedSet             int64
	retainedBytes            int64
	sentRequests             int
	observeSequence          uint32
	observePresent           bool
	observeTime              time.Time
	authenticatedSequence    uint64
	hasAuthenticatedSequence bool
	bodyType                 message.Type
	bodyTypeSet              bool
	terminal                 bool
	representationCode       codes.Code
	// piggybacked is set when a payload of the representation was a
	// piggybacked response with Observe (see isLateNotification).
	piggybacked bool
	// repeatable is set when recovery may resend the whole request (see
	// repeatableRequest).
	repeatable bool
	// abandoned is set when a notification was given up after a refused
	// request for its blocks, until a newer one starts (see
	// handleUnblockedResponse).
	abandoned bool
	// abandonedFirst is set when the notification given up had its first
	// payload, NUM 0, which is then never requested again (see
	// skipAbandoned).
	abandonedFirst bool
	// bodyTokens holds the tokens of the newest requests for blocks of the
	// body being received, oldest first in bodyTokenOrder, which tell a
	// refusal of one of them from a late response to a request of something
	// else, such as a notification replaced or given up before or a payload
	// of a Q-Block1 request body (see rememberBodyToken).
	bodyTokens     map[string]struct{}
	bodyTokenOrder []string
}

// qBodyTokenWindow is how many request tokens of a body a receiver keeps: the
// most tokens an exchange of a UDP connection keeps routed for a body, its own
// and the request tokens of two sets of the largest MaxPayloads and one more
// request. A response to an older token does not reach the receiver there;
// with an exchange that routes more tokens, it answers a request for a set the
// body has already moved past, and it is ignored.
const qBodyTokenWindow = 2*maxQBlockPayloads + 2

type qBlock2RepresentationCompleter interface {
	CompleteQBlock2Representation(message.Token, uint64) error
}

func (s *q2BodyReceiver[C]) send(nums []int64, more, recovery bool) error {
	for offset := 0; offset < len(nums); {
		part, added, err := s.buildRequestPart(nums[offset:], more, recovery)
		if err != nil {
			return err
		}
		offset += added
		s.sentRequests++
		err = sendRequest(s.exchange, part, s.sentRequests > 1)
		s.b.cc.ReleaseMessage(part)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *q2BodyReceiver[C]) buildRequestPart(nums []int64, more, recovery bool) (*pool.Message, int, error) {
	part, err := s.newRequest(recovery)
	if err != nil {
		return nil, 0, err
	}
	if budget, ok := any(s.b.cc).(interface {
		QBlockDatagramBudget(*pool.Message) (baseSize, perOptionOverhead, limit uint64, err error)
	}); ok {
		added, err := s.addQBlockOptionsWithinBudget(part, nums, more, budget)
		if err != nil {
			s.b.cc.ReleaseMessage(part)
			return nil, 0, err
		}
		if added == 0 {
			s.b.cc.ReleaseMessage(part)
			return nil, 0, ErrQBlockTooLarge
		}
		if err := addQBlockOptions(part, s.szx, nums[:added], more); err != nil {
			s.b.cc.ReleaseMessage(part)
			return nil, 0, err
		}
		if err := validateQBlockDatagram(s.b.cc, part); err != nil {
			s.b.cc.ReleaseMessage(part)
			return nil, 0, err
		}
		return part, added, nil
	}

	added := 0
	for _, num := range nums {
		value, err := EncodeQBlockOption(s.szx, num, more)
		if err != nil {
			s.b.cc.ReleaseMessage(part)
			return nil, 0, err
		}
		part.AddOptionUint32(message.QBlock2, value)
		if err = validateQBlockDatagram(s.b.cc, part); err != nil {
			part.Remove(message.QBlock2)
			if added == 0 {
				s.b.cc.ReleaseMessage(part)
				return nil, 0, err
			}
			if err := addQBlockOptions(part, s.szx, nums[:added], more); err != nil {
				s.b.cc.ReleaseMessage(part)
				return nil, 0, err
			}
			break
		}
		added++
	}
	if added == 0 {
		s.b.cc.ReleaseMessage(part)
		return nil, 0, ErrQBlockTooLarge
	}
	return part, added, nil
}

func (s *q2BodyReceiver[C]) addQBlockOptionsWithinBudget(
	part *pool.Message,
	nums []int64,
	more bool,
	budget interface {
		QBlockDatagramBudget(*pool.Message) (baseSize, perOptionOverhead, limit uint64, err error)
	},
) (int, error) {
	baseSize, perOptionOverhead, limit, err := budget.QBlockDatagramBudget(part)
	if err != nil {
		return 0, err
	}
	tailAdjustment, previousID, err := qBlockOptionTailAdjustment(part.Options())
	if err != nil {
		return 0, err
	}
	baseSize, err = applyQBlockTailAdjustment(baseSize, tailAdjustment)
	if err != nil {
		return 0, err
	}
	if baseSize > limit {
		return 0, nil
	}
	return s.countFittingQBlockOptions(nums, more, baseSize, perOptionOverhead, limit, previousID)
}

func applyQBlockTailAdjustment(baseSize uint64, tailAdjustment int64) (uint64, error) {
	if tailAdjustment < 0 {
		decrease, err := pkgMath.SafeCastTo[uint64](-(tailAdjustment + 1))
		if err != nil {
			return 0, err
		}
		decrease++
		if decrease > baseSize {
			return 0, errors.New("invalid Q-Block datagram size estimate")
		}
		return baseSize - decrease, nil
	}
	increase, err := pkgMath.SafeCastTo[uint64](tailAdjustment)
	if err != nil {
		return 0, err
	}
	if increase > ^uint64(0)-baseSize {
		return 0, errors.New("Q-Block datagram size estimate overflow")
	}
	return baseSize + increase, nil
}

func (s *q2BodyReceiver[C]) countFittingQBlockOptions(
	nums []int64,
	more bool,
	baseSize, perOptionOverhead, limit uint64,
	previousID message.OptionID,
) (int, error) {
	size := baseSize
	added := 0
	for _, num := range nums {
		value, err := EncodeQBlockOption(s.szx, num, more)
		if err != nil {
			return 0, err
		}
		option, err := newQBlockMessageOption(value)
		if err != nil {
			return 0, err
		}
		increment, err := encodedOptionSize(option, previousID)
		if err != nil {
			return 0, err
		}
		incrementSize, err := pkgMath.SafeCastTo[uint64](increment)
		if err != nil {
			return 0, err
		}
		if size > limit || incrementSize > limit-size ||
			perOptionOverhead > limit-size-incrementSize {
			break
		}
		size += incrementSize + perOptionOverhead
		added++
		previousID = message.QBlock2
	}
	return added, nil
}

func qBlockOptionTailAdjustment(options message.Options) (int64, message.OptionID, error) {
	var previousID message.OptionID
	for _, option := range options {
		switch {
		case option.ID < message.QBlock2:
			previousID = option.ID
		case option.ID == message.QBlock2:
			return 0, 0, errors.New("Q-Block2 option already present in request part")
		default:
			originalSize, err := encodedOptionSize(option, previousID)
			if err != nil {
				return 0, 0, err
			}
			insertedSize, err := encodedOptionSize(option, message.QBlock2)
			if err != nil {
				return 0, 0, err
			}
			return int64(insertedSize - originalSize), previousID, nil
		}
	}
	return 0, previousID, nil
}

func newQBlockMessageOption(value uint32) (message.Option, error) {
	var encoded [4]byte
	length, err := message.EncodeUint32(encoded[:], value)
	if err != nil {
		return message.Option{}, err
	}
	return message.Option{ID: message.QBlock2, Value: encoded[:length]}, nil
}

func encodedOptionSize(option message.Option, previousID message.OptionID) (int, error) {
	size, err := option.Marshal(nil, previousID)
	if err != nil && !errors.Is(err, message.ErrTooSmall) {
		return 0, err
	}
	return size, nil
}

func (s *q2BodyReceiver[C]) newRequest(recovery bool) (*pool.Message, error) {
	part := s.b.cloneMessage(s.req)
	part.SetMessageID(0)
	part.Remove(message.ETag)
	part.Remove(message.QBlock1)
	part.Remove(message.QBlock2)
	if s.req.Code() == codes.FETCH {
		if err := copyRequestBody(s.req, part); err != nil {
			s.b.cc.ReleaseMessage(part)
			return nil, err
		}
	} else {
		part.SetBody(nil)
	}
	if recovery || s.sentRequests > 0 {
		token, err := s.exchange.NewToken()
		if err != nil {
			s.b.cc.ReleaseMessage(part)
			return nil, err
		}
		part.SetToken(token)
		part.Remove(message.Observe)
		s.rememberBodyToken(token)
	}
	return part, nil
}

// rememberBodyToken records the token of a request for blocks of the body,
// forgetting the oldest one past qBodyTokenWindow.
func (s *q2BodyReceiver[C]) rememberBodyToken(token message.Token) {
	if s.bodyTokens == nil {
		s.bodyTokens = make(map[string]struct{})
	}
	if _, ok := s.bodyTokens[string(token)]; ok {
		// A token is recorded once, as the newest one: eviction of an
		// older entry of it would forget a token still in use.
		if i := slices.Index(s.bodyTokenOrder, string(token)); i >= 0 {
			s.bodyTokenOrder = slices.Delete(s.bodyTokenOrder, i, i+1)
		}
	} else if len(s.bodyTokenOrder) >= qBodyTokenWindow {
		delete(s.bodyTokens, s.bodyTokenOrder[0])
		s.bodyTokenOrder = slices.Delete(s.bodyTokenOrder, 0, 1)
	}
	s.bodyTokens[string(token)] = struct{}{}
	s.bodyTokenOrder = append(s.bodyTokenOrder, string(token))
}

func copyRequestBody(source, destination *pool.Message) error {
	body := source.Body()
	if body == nil {
		destination.SetBody(nil)
		return nil
	}
	position, err := body.Seek(0, io.SeekCurrent)
	if err != nil {
		return fmt.Errorf("get request body position: %w", err)
	}
	if _, err := body.Seek(0, io.SeekStart); err != nil {
		_, restoreErr := body.Seek(position, io.SeekStart)
		return errors.Join(fmt.Errorf("rewind request body: %w", err), restoreErr)
	}
	data, readErr := io.ReadAll(body)
	_, restoreErr := body.Seek(position, io.SeekStart)
	if readErr != nil {
		return errors.Join(fmt.Errorf("read request body: %w", readErr), restoreErr)
	}
	if restoreErr != nil {
		return fmt.Errorf("restore request body position: %w", restoreErr)
	}
	destination.SetBody(bytes.NewReader(data))
	return nil
}

func validateQBlockDatagram(client any, part *pool.Message) error {
	validator, ok := client.(interface {
		ValidateQBlockDatagram(*pool.Message) error
	})
	if !ok {
		return nil
	}
	return validator.ValidateQBlockDatagram(part)
}

func addQBlockOptions(part *pool.Message, szx SZX, nums []int64, more bool) error {
	for _, num := range nums {
		value, err := EncodeQBlockOption(szx, num, more)
		if err != nil {
			return err
		}
		part.AddOptionUint32(message.QBlock2, value)
	}
	return nil
}

// receive waits for the next response until a new deadline, or, after an
// ignored response, until the deadline of the wait that received it: an
// ignored response must not put off the recovery of missing payloads.
func (s *q2BodyReceiver[C]) receive() (*pool.Message, error) {
	if !s.keepReceiveDeadline || s.receiveDeadline.IsZero() {
		s.receiveDeadline = time.Now().Add(s.b.config.NonReceiveTimeout << s.retries)
		if !s.partialExpires.IsZero() && s.partialExpires.Before(s.receiveDeadline) {
			s.receiveDeadline = s.partialExpires
		}
	}
	s.keepReceiveDeadline = false
	return receiveQBlockResponseTo(s.req, s.exchange, s.receiveDeadline, s.b.cc.ReleaseMessage, s.isLateNotification)
}

func (s *q2BodyReceiver[C]) recover(receiveErr error) error {
	if s.req.Context().Err() != nil {
		return s.req.Context().Err()
	}
	if errors.Is(receiveErr, context.Canceled) {
		return receiveErr
	}
	if !errors.Is(receiveErr, context.DeadlineExceeded) {
		return receiveErr
	}
	if !s.partialExpires.IsZero() && !s.partialExpires.After(time.Now()) {
		return ErrQBlockIncomplete
	}
	if s.abandoned {
		// No payload of a notification given up is requested again: wait
		// for a newer one until the partial body would have expired.
		return nil
	}
	if s.retries >= s.b.config.NonMaxRetransmit {
		return fmt.Errorf("Q-Block2 recovery: %w: %w", ErrQBlockRecoveryExhausted, receiveErr)
	}
	s.retries++
	if s.assembly == nil {
		if !s.repeatable {
			return nil
		}
		return s.send([]int64{0}, true, true)
	}
	nums := qMissingSet(s.assembly.missingSet(s.b.config.MaxPayloads), s.b.config.MaxPayloads)
	if len(nums) == 0 {
		return ErrQBlockIncomplete
	}
	s.requestedSet = nums[0] / s.b.config.MaxPayloads
	return s.send(nums, false, true)
}

// repeatableRequest reports whether no-response recovery may resend the whole
// request. The resend carries a new token and Message ID, so the server cannot
// detect it as a duplicate (RFC 7252 section 4.5) and executes it again.
// Only a Non-confirmable request is resent: a Confirmable one awaits its
// response once acknowledged. Of the methods only the idempotent GET, FETCH,
// DELETE, PUT and iPATCH are resent; POST, PATCH and any other code are not.
// Only a FETCH is resent with its body: the resend drops any other body, so a
// PUT or iPATCH with a body is not resent, as it would not be the same request.
// Neither is an Observe registration or deregistration, whose resend lacks the
// Observe option, nor a conditional request (If-Match, If-None-Match), which
// may fail with 4.12 (Precondition Failed) once the first one changed the
// state. A resent DELETE may still answer 4.04 (Not Found).
func repeatableRequest(req *pool.Message) bool {
	if req.Type() != message.NonConfirmable || req.HasOption(message.Observe) ||
		req.HasOption(message.IfMatch) || req.HasOption(message.IfNoneMatch) {
		return false
	}
	switch req.Code() {
	case codes.FETCH:
		return true
	case codes.GET, codes.DELETE, codes.PUT, codes.IPATCH:
		return req.Body() == nil
	default:
		return false
	}
}

func (s *q2BodyReceiver[C]) newRepresentation(response *pool.Message, szx SZX, size uint32, etag []byte) error {
	assembly, err := NewAssembly(szx, int64(size), q1DefaultMaxBodySize, q1MaxTrackedBlocks)
	if err != nil {
		return err
	}
	s.szx, s.assembly, s.etag = szx, assembly, bytes.Clone(etag)
	s.bodyTypeSet, s.abandoned, s.abandonedFirst = false, false, false
	s.observePresent = false
	s.representationCode = response.Code()
	if sequence, sequenceErr := response.Observe(); sequenceErr == nil {
		s.observeSequence, s.observePresent, s.observeTime = sequence, true, time.Now()
	}
	// The sequence of a body replaced or given up was retired with it (see
	// dropBody): a body without one of its own, such as one that ends the
	// observation, does not take it, or completing the body would retire it
	// again (see finish).
	s.authenticatedSequence, s.hasAuthenticatedSequence = observation.AuthenticatedSequenceNumber(response.Context())
	maxAge, maxAgeErr := response.GetOptionUint32(message.MaxAge)
	if maxAgeErr != nil {
		maxAge = 60
	}
	partialLifetime := time.Duration(maxAge) * time.Second
	if maxAge == 0 {
		partialLifetime = s.b.config.NonPartialTimeout()
	}
	s.partialExpires = time.Now().Add(min(s.b.config.NonPartialTimeout(), partialLifetime))
	return nil
}

// representation checks identity before retaining bytes; older representations
// can still arrive late or from the route queue after a newer notification starts.
func (s *q2BodyReceiver[C]) representation(response *pool.Message, szx SZX) (bool, error) {
	size, etag, err := Q2RepresentationIdentity(response)
	if err != nil {
		return false, err
	}
	sequence, sequenceErr := response.Observe()
	changed := s.representationChanged(response.Code(), size, etag)
	if s.skipAfterTerminal(response, changed) {
		return true, nil
	}
	terminal := s.registrationTerminal(response)
	if !terminal && s.skipAbandoned(response, etag, sequence, sequenceErr) {
		return true, nil
	}
	if changed && s.skipOtherBody(response, sequence, sequenceErr, terminal) {
		return true, nil
	}
	if s.assembly == nil {
		s.terminal = terminal
		return false, s.newRepresentation(response, szx, size, etag)
	}
	if changed || szx != s.szx {
		return false, ErrQBlockConflict
	}
	if terminal {
		s.terminal, s.observePresent = true, false
	}
	if s.isNewerSequence(response, sequence, sequenceErr) {
		s.observeSequence, s.observeTime = sequence, time.Now()
		if authenticatedSequence, ok := observation.AuthenticatedSequenceNumber(response.Context()); ok {
			s.authenticatedSequence, s.hasAuthenticatedSequence = authenticatedSequence, true
		}
	}
	return false, nil
}

// skipOtherBody reports whether response, a payload of another body than the
// one being received, is skipped. Otherwise the body being received is
// released when response may take its place.
func (s *q2BodyReceiver[C]) skipOtherBody(response *pool.Message, sequence uint32, sequenceErr error, terminal bool) bool {
	switch {
	case deregistration.IsRequest(s.req):
		if !s.replaceableByDeregistration() {
			// A payload on the token of a request for blocks of this body
			// (see bodyTokens) is no rest of another response: the body
			// changed at the server and cannot be completed.
			_, current := s.bodyTokens[string(response.Token())]
			return !current
		}
		if !q2StartsRepresentation(response) {
			return true
		}
	case s.observePresent:
		if !s.isNewerSequence(response, sequence, sequenceErr) && !terminal {
			return true
		}
	default:
		return false
	}
	s.dropBody()
	return false
}

// replaceableByDeregistration reports whether the body being received for a
// deregistration may be the rest of the response to a refresh of the
// registration, whose payloads after the first are not matched by message ID:
// its first payload has not come. The first payload of another body, or a
// response in one message, then takes its place, and once the first payload
// of a body came, the payloads of another one are skipped. A body of the same
// representation is not told apart, and one of which nothing else comes is
// completed: without Observe, both tell that the observation ended.
func (s *q2BodyReceiver[C]) replaceableByDeregistration() bool {
	if s.assembly == nil || !deregistration.IsRequest(s.req) {
		return false
	}
	next, _ := s.assembly.FirstMissing()
	return next == 0
}

// skipAbandoned reports whether a payload received after a notification was
// given up belongs to that notification or to an older one, rather than to a
// newer notification, which is received as a new body.
//
// Every payload of a body carries the Observe value of its notification (RFC
// 9177, Section 4.5), so a payload whose Observe value is not newer is
// skipped, and one with a newer value starts a new body even with the same
// ETag: a server may derive the ETag from the content, which a newer
// notification may leave unchanged.
//
// Under OSCORE, the Observe value and the authenticated sequence come from
// the Partial IV, which each payload has of its own (RFC 8613, Section
// 4.1.3.5.2): a late payload of the notification given up looks newer, and
// only its ETag (RFC 9177, Section 4.4) tells it from a newer notification.
// Such a payload is skipped, or it would start the notification given up
// again and repeat the requests the server refused. Only when the
// notification given up had its NUM 0, which is then never requested again,
// does a NUM 0 with a newer sequence on the observation token start a newer
// notification of unchanged content: a notification arrives on that token
// only, while a late NUM 0 answering an older recovery request, protected
// with a Partial IV of its own, looks newer as well. Otherwise a newer notification of unchanged content is skipped as
// well: the receiver waits for one with another ETag, or for its NUM 0 when
// the one given up had its NUM 0, and without one the transfer ends with
// ErrQBlockIncomplete when the partial body would have expired.
func (s *q2BodyReceiver[C]) skipAbandoned(response *pool.Message, etag []byte, sequence uint32, sequenceErr error) bool {
	if !s.abandoned {
		return false
	}
	if s.hasAuthenticatedSequence && response.Code() == s.representationCode && bytes.Equal(etag, s.etag) {
		return !s.abandonedFirst || !q2StartsRepresentation(response) ||
			!bytes.Equal(response.Token(), s.req.Token()) || !s.isNewerSequence(response, sequence, sequenceErr)
	}
	return !s.isNewerSequence(response, sequence, sequenceErr)
}

// Q2RepresentationIdentity returns the Size2 and the ETag that identify the
// representation a Q-Block2 payload belongs to, or ErrInvalidOptionBlock2
// when either is missing or the ETag is longer than 8 bytes.
func Q2RepresentationIdentity(response *pool.Message) (uint32, []byte, error) {
	size, sizeErr := response.GetOptionUint32(message.Size2)
	etag, etagErr := response.GetOptionBytes(message.ETag)
	if sizeErr != nil || etagErr != nil || len(etag) == 0 || len(etag) > 8 {
		return 0, nil, ErrInvalidOptionBlock2
	}
	return size, etag, nil
}

func (s *q2BodyReceiver[C]) representationChanged(code codes.Code, size uint32, etag []byte) bool {
	return s.assembly != nil && (!bytes.Equal(s.etag, etag) ||
		int64(size) != s.assembly.bodySize || code != s.representationCode)
}

func (s *q2BodyReceiver[C]) skipAfterTerminal(response *pool.Message, changed bool) bool {
	return s.terminal && (response.HasOption(message.Observe) || changed && !s.registrationTerminal(response))
}

func (s *q2BodyReceiver[C]) isNewerSequence(response *pool.Message, sequence uint32, err error) bool {
	authenticatedSequence, authenticated := observation.AuthenticatedSequenceNumber(response.Context())
	// Once the observation has an authenticated sequence, a notification
	// without one, such as an unprotected one, is older, whatever its Observe
	// value (see observation.NewerAuthenticatedSequence).
	if newer, ordered := observation.NewerAuthenticatedSequence(authenticatedSequence, authenticated,
		s.authenticatedSequence, s.hasAuthenticatedSequence); ordered {
		return newer
	}
	return s.observePresent && err == nil && sequence != s.observeSequence &&
		observation.ValidSequenceNumber(s.observeSequence, sequence, s.observeTime, time.Now())
}

func (s *q2BodyReceiver[C]) add(response *pool.Message, num int64, more bool) (bool, bool, error) {
	payload, err := readQBody(response)
	if err != nil {
		return false, false, err
	}
	cost := qBlockCost(payload)
	if !s.b.qReserveClientBytes(cost) {
		return false, false, ErrQBlockTooLarge
	}
	complete, duplicate, err := s.assembly.Add(num, more, payload)
	if duplicate || err != nil {
		s.b.qReleaseClientBytes(cost)
	} else {
		s.retainedBytes += cost
	}
	return complete, duplicate, err
}

func (s *q2BodyReceiver[C]) advance(num int64) error {
	next, _ := s.assembly.FirstMissing()
	resume := s.requestedSet >= 0 && next/s.b.config.MaxPayloads > s.requestedSet
	if resume {
		s.requestedSet, s.retries = -1, 0
	}
	// A completed recovery set must resume the remaining body explicitly:
	// a peer may have stopped its original burst after the missing payloads.
	// Otherwise CON senders advance on ACKs, while NON can accelerate its set.
	if (s.req.Type() == message.NonConfirmable || resume) && next%s.b.config.MaxPayloads == 0 && next > s.continued {
		s.continued = next
		return s.send([]int64{next}, true, true)
	}
	if num/s.b.config.MaxPayloads > next/s.b.config.MaxPayloads && s.requestedSet != next/s.b.config.MaxPayloads {
		s.requestedSet = next / s.b.config.MaxPayloads
		return s.send(qMissingSet(s.assembly.missingSet(s.b.config.MaxPayloads), s.b.config.MaxPayloads), false, true)
	}
	return nil
}

func (s *q2BodyReceiver[C]) acceptBodyType(response *pool.Message) error {
	mode := response.Type()
	if mode == message.Acknowledgement {
		mode = message.Confirmable
	}
	if mode != message.Confirmable && mode != message.NonConfirmable ||
		s.bodyTypeSet && mode != s.bodyType {
		return ErrInvalidOptionBlock2
	}
	s.bodyType, s.bodyTypeSet = mode, true
	s.req.SetType(mode)
	return nil
}

func validQ2Response(response *pool.Message) bool {
	return !response.HasOption(message.Block1) && !response.HasOption(message.Block2) &&
		optionCount(response, message.QBlock2) == 1 &&
		optionCount(response, message.Size2) == 1 && optionCount(response, message.ETag) == 1
}

// isLateNotification reports whether response is a late notification
// received for a deregistration (see package deregistration). A payload of the
// representation whose first payload was the piggybacked response to the
// deregistration is not: every payload of a body carries the same Observe
// option (RFC 9177 section 4.5), and only the first one is piggybacked. A
// payload with another Observe value belongs to another notification, even
// of an unchanged representation.
func (s *q2BodyReceiver[C]) isLateNotification(response *pool.Message) bool {
	if !deregistration.IsLateNotification(s.req, response) {
		return false
	}
	if !s.piggybacked || s.assembly == nil {
		return true
	}
	size, etag, err := Q2RepresentationIdentity(response)
	if err != nil || s.representationChanged(response.Code(), size, etag) {
		return true
	}
	sequence, err := response.Observe()
	return err != nil || !s.observePresent || sequence != s.observeSequence
}

// q2Outcome is what a Q-Block2 payload does to the body being received.
type q2Outcome int

const (
	// q2Skipped: the payload adds no block, as a duplicate, a late
	// notification or a payload of a notification replaced or given up.
	q2Skipped q2Outcome = iota
	// q2Added: the payload adds a block to the body.
	q2Added
	// q2Completed: the payload completes the body.
	q2Completed
)

func (s *q2BodyReceiver[C]) accept(response *pool.Message) (q2Outcome, error) {
	if s.isLateNotification(response) {
		return q2Skipped, nil
	}
	if !validQ2Response(response) {
		return q2Skipped, ErrInvalidOptionBlock2
	}
	value, optionErr := response.GetOptionUint32(message.QBlock2)
	szx, num, more, err := DecodeQBlockOption(value)
	if optionErr != nil || err != nil || szx > s.maxSZX {
		return q2Skipped, ErrInvalidOptionBlock2
	}
	skip, err := s.representation(response, szx)
	if err != nil || skip {
		return q2Skipped, err
	}
	if response.MatchedByMessageID() && response.HasOption(message.Observe) {
		s.piggybacked = true
	}
	if err = s.acceptBodyType(response); err != nil {
		return q2Skipped, err
	}
	complete, duplicate, err := s.add(response, num, more)
	switch {
	case err != nil || duplicate:
		return q2Skipped, err
	case complete:
		return q2Completed, nil
	}
	// Its payload is in the assembly, and nothing charges its options, while
	// advance may wait for the ACK of a request.
	response.Reset()
	return q2Added, s.advance(num)
}

func (s *q2BodyReceiver[C]) finish(response *pool.Message) (*pool.Message, error) {
	body, err := s.assembly.ReadSeeker()
	if err != nil {
		s.b.cc.ReleaseMessage(response)
		return nil, err
	}
	if s.hasAuthenticatedSequence {
		if completer, ok := s.exchange.(qBlock2RepresentationCompleter); ok {
			if err := completer.CompleteQBlock2Representation(s.req.Token(), s.authenticatedSequence); err != nil {
				s.b.cc.ReleaseMessage(response)
				return nil, fmt.Errorf("complete authenticated Q-Block2 representation: %w", err)
			}
		}
	}
	response.Remove(message.QBlock2)
	response.Remove(message.Size2)
	response.SetBody(body)
	response.SetToken(s.req.Token())
	if s.observePresent {
		response.SetObserve(s.observeSequence)
	}
	if s.hasAuthenticatedSequence {
		observation.SetAuthenticatedSequenceNumber(response, s.authenticatedSequence)
	}
	return response, nil
}

// ReceiveQBlock2 consumes a Q body through an existing exchange, taking ownership
// of initial when supplied. Notification exchanges retain the observation token.
// With initial the request was answered before, and req may lack its body, sent
// with Q-Block1, so recovery never resends the whole request.
func (b *Engine[C]) ReceiveQBlock2(req *pool.Message, szx SZX, exchange Exchange, initial *pool.Message) (*pool.Message, error) {
	return b.receiveQBlock2(req, szx, exchange, initial, initial == nil && repeatableRequest(req))
}

func (b *Engine[C]) receiveQBlock2(req *pool.Message, szx SZX, exchange Exchange, initial *pool.Message,
	repeatable bool,
) (*pool.Message, error) {
	// Only a request that is not sent yet can be refused. initial, e.g. a
	// notification, was already acknowledged: its exchange bounds the transfer.
	if initial == nil {
		if !b.qReserveClientTransfer() {
			return nil, ErrQBlockTooLarge
		}
		defer b.qReleaseClientTransfer()
	}
	s := &q2BodyReceiver[C]{
		b: b, req: req, exchange: exchange, szx: szx, maxSZX: szx, requestedSet: -1, repeatable: repeatable,
	}
	defer func() { b.qReleaseClientBytes(s.retainedBytes) }()
	if initial != nil {
		s.sentRequests = 1
	} else if err := s.send([]int64{0}, true, false); err != nil {
		return nil, err
	}
	for {
		response, receiveErr := initial, error(nil)
		initial = nil
		if response == nil {
			response, receiveErr = s.receive()
		}
		if result, done, err := s.handleReceived(response, receiveErr); done {
			return result, err
		}
	}
}

// handleReceived handles the result of a wait for a response and reports
// whether the transfer ends with the returned response or error.
func (s *q2BodyReceiver[C]) handleReceived(response *pool.Message, receiveErr error) (*pool.Message, bool, error) {
	if receiveErr != nil {
		if err := s.recover(receiveErr); err != nil {
			return nil, true, err
		}
		return nil, false, nil
	}
	if oscore.IsUnprotectedError(response.Context()) {
		return s.unprotectedError(response)
	}
	if !response.HasOption(message.QBlock2) {
		return s.handleUnblockedResponse(response)
	}
	outcome, err := s.accept(response)
	if err != nil {
		s.b.cc.ReleaseMessage(response)
		return nil, true, err
	}
	if outcome == q2Completed {
		result, err := s.finish(response)
		return result, true, err
	}
	s.b.cc.ReleaseMessage(response)
	if outcome == q2Skipped {
		// A payload that adds no block, such as a duplicate or a late
		// payload of a notification given up, must not put off recovery.
		return s.ignored()
	}
	return nil, false, nil
}

// unprotectedError handles an unprotected OSCORE error, which carries no
// payload of the body, and reports whether the transfer ends with the
// returned response or error. Anyone on the path could have sent it (RFC 8613
// Appendix D.5.3), so once a payload of the body has been received it is
// ignored and the transfer goes on. Before any payload it answers the
// request, whatever its code, 4.02 (Bad Option) included.
func (s *q2BodyReceiver[C]) unprotectedError(response *pool.Message) (*pool.Message, bool, error) {
	if s.assembly == nil && !s.abandoned {
		response.SetToken(s.req.Token())
		return response, true, nil
	}
	s.b.cc.ReleaseMessage(response)
	return s.ignored()
}

// ignored goes on with the transfer after a response that is ignored or a
// payload that adds no block, which must not put off the recovery of missing
// payloads: the next wait ends when the wait that received it would have
// ended. Before the first wait there is no deadline to keep.
func (s *q2BodyReceiver[C]) ignored() (*pool.Message, bool, error) {
	if !s.receiveDeadline.IsZero() && !time.Now().Before(s.receiveDeadline) {
		// The exchange returns queued responses without checking its
		// deadline: a stream of ignored responses must not keep the missing
		// payloads from being recovered.
		if err := s.recover(context.DeadlineExceeded); err != nil {
			return nil, true, err
		}
		return nil, false, nil
	}
	s.keepReceiveDeadline = true
	return nil, false, nil
}

// handleUnblockedResponse consumes a response without a Q-Block2 option.
//
// Every request this receiver sends after the first one, for the rest of the
// body or for missing payloads, has a token of its own and no Observe option
// (RFC 9177, Sections 4.4 and 4.5), as has each payload of a Q-Block1 request
// body after the first one. While a body is being received, an error response
// without Q-Block2 on the token of one of the newest of these requests of the
// body (see bodyTokens), whatever its code, only refuses that request: the
// server replaced or released the body, or cannot serve it now (4.00, 4.08,
// 4.13, 4.29, 5.00, 5.03, an error of a proxy, ...). It is not the response to
// the original request and it is no notification, so it cannot end an
// observation (RFC 7641, Section 3.2). A response on another token answers a
// request of something else, such as a notification replaced or given up
// before or a payload of a Q-Block1 request body, and is ignored. Otherwise:
//   - a notification of a live observation is given up (RFC 9177, Section 4.4
//     lets the client ignore a partial body): no further requests are sent for
//     it, and the receiver keeps waiting for a newer notification;
//   - for an Observe registration whose body is the final response, because
//     the server did not accept the registration or ended the observation,
//     the refusal is still that final response: a response without Observe on
//     the registration token is what ends the observation locally, settles a
//     pending registration (see observation.Handler) and tells the caller
//     that the final body could not be completed;
//   - any other request fails with ErrQBlockIncomplete, as when the missing
//     payloads never arrive: the request may already have been executed.
//
// A 4.02 (Bad Option) and a success response without Q-Block2 do not follow
// RFC 9177 and fail the transfer as before, and responses on the request
// token are handled by requestTokenResponse.
func (s *q2BodyReceiver[C]) handleUnblockedResponse(response *pool.Message) (*pool.Message, bool, error) {
	onRequestToken := bytes.Equal(response.Token(), s.req.Token())
	if onRequestToken && s.replaceableByDeregistration() {
		s.dropBody()
	}
	if s.assembly == nil && !s.abandoned {
		result, err := s.unblocked(response)
		return result, true, err
	}
	if onRequestToken {
		return s.requestTokenResponse(response)
	}
	if _, current := s.bodyTokens[string(response.Token())]; !current {
		s.b.cc.ReleaseMessage(response)
		return s.ignored()
	}
	if response.Code() < codes.BadRequest || response.Code() == codes.BadOption {
		result, err := s.unblocked(response)
		return result, true, err
	}
	switch {
	case s.liveObservation():
		s.b.cc.ReleaseMessage(response)
		s.abandon()
		return s.ignored()
	case s.observes():
		result, err := s.unblocked(response)
		return result, true, err
	default:
		s.b.cc.ReleaseMessage(response)
		return nil, true, ErrQBlockIncomplete
	}
}

// requestTokenResponse handles a response without Q-Block2 on the request
// token once a body is being received, or after a notification was given up.
// A notification of a live observation without Q-Block2, whose
// representation fits in one message, replaces the notification being
// received or given up when its Observe value is newer, in the order the
// observation receives its notifications (RFC 7641, Section 3.4), and is
// ignored otherwise. Once the body ends the observation, a response with
// Observe is an older notification and is ignored, as are its payloads with
// Q-Block2 (see skipAfterTerminal). Any other response is handled by
// unblocked.
func (s *q2BodyReceiver[C]) requestTokenResponse(response *pool.Message) (*pool.Message, bool, error) {
	if s.terminal && response.HasOption(message.Observe) {
		s.b.cc.ReleaseMessage(response)
		return s.ignored()
	}
	if !s.liveObservation() || !response.HasOption(message.Observe) || response.Code() >= codes.BadRequest {
		result, err := s.unblocked(response)
		return result, true, err
	}
	sequence, sequenceErr := response.Observe()
	if !s.isNewerSequence(response, sequence, sequenceErr) {
		s.b.cc.ReleaseMessage(response)
		return s.ignored()
	}
	if response.HasOption(message.Block2) {
		// A Block2 payload is one block of its body only (RFC 7959,
		// Section 2.2), which this receiver does not reassemble: the
		// transfer fails as for any other success response without Q-Block2.
		result, err := s.unblocked(response)
		return result, true, err
	}
	if s.assembly != nil {
		// The notification replaced is retired as one given up is; one
		// given up before was retired then.
		s.retireAuthenticatedPayloads()
	}
	return response, true, nil
}

// liveObservation reports whether the body being received is a notification
// of an observation that goes on after it: the request registers an
// observation, and the body carries Observe and does not end it.
func (s *q2BodyReceiver[C]) liveObservation() bool {
	return s.observes() && !s.terminal && s.observePresent
}

// abandon gives up the notification being received after the server refused
// a request for its blocks, releasing its payloads and recovery tokens. Its
// ETag and Observe value are kept, so that its late payloads are told from
// those of a newer notification (see representation).
func (s *q2BodyReceiver[C]) abandon() {
	if s.assembly != nil {
		next, _ := s.assembly.FirstMissing()
		s.abandonedFirst = next > 0
	}
	s.dropBody()
	s.abandoned = true
}

// dropBody releases the payloads of the body being received, replaced or
// given up, and the tokens of its requests, and retires the replay state of
// its protected payloads (see retireAuthenticatedPayloads).
func (s *q2BodyReceiver[C]) dropBody() {
	s.retireAuthenticatedPayloads()
	s.b.qReleaseClientBytes(s.retainedBytes)
	s.retainedBytes, s.assembly = 0, nil
	s.continued, s.retries, s.requestedSet = 0, 0, -1
	s.retireBodyTokens()
}

// retireAuthenticatedPayloads retires the replay state of the protected
// payloads of a notification replaced or given up, as completing it does
// (see finish), before a newer notification takes its sequence: none of them
// is accepted again, and they no longer take room in the replay window of the
// observation (RFC 8613, Section 7.4) from newer notifications.
// The state of payloads with a newer sequence is kept. When it cannot be
// retired, such as when the sequence is no longer tracked, the state is left
// as it is, to be retired by the next notification completed.
func (s *q2BodyReceiver[C]) retireAuthenticatedPayloads() {
	if !s.hasAuthenticatedSequence {
		return
	}
	if completer, ok := s.exchange.(qBlock2RepresentationCompleter); ok {
		_ = completer.CompleteQBlock2Representation(s.req.Token(), s.authenticatedSequence)
	}
}

// retireBodyTokens releases the tokens of the requests for blocks of a
// notification replaced or given up, keeping the observation token.
func (s *q2BodyReceiver[C]) retireBodyTokens() {
	clear(s.bodyTokens)
	s.bodyTokenOrder = s.bodyTokenOrder[:0]
	if retirer, ok := s.exchange.(AliasRetirer); ok {
		retirer.RetireAliases(s.req.Token())
	}
}

func (s *q2BodyReceiver[C]) observes() bool {
	observe, err := s.req.Observe()
	return err == nil && observe == 0
}

// partialBlock2 tells whether response carries an RFC 7959 Block2 option that
// does not describe a whole body: NUM is not 0 or M is set. A Q-Block exchange
// cannot fetch the other blocks, so such a response must not be taken as the
// whole body. An invalid Block2 counts as partial on purpose, since the body it
// describes is unknown: a repeated Block2 option, a value longer than 3 bytes
// (RFC 7959 §2.1) and an undecodable value, including the reserved SZX 7 (RFC
// 7959 §2.2).
func partialBlock2(response *pool.Message) bool {
	count := 0
	for _, option := range response.Options() {
		if option.ID != message.Block2 {
			continue
		}
		count++
		if count > 1 || len(option.Value) > 3 {
			return true
		}
	}
	if count == 0 {
		return false
	}
	value, err := response.GetOptionUint32(message.Block2)
	if err != nil {
		return true
	}
	_, num, more, err := DecodeQBlockOption(value)
	return err != nil || num != 0 || more
}

// partialBlock2Error is the error of a response with a partial or invalid
// Block2 (see partialBlock2) and without Q-Block2. When first, the response
// answers the request before any Q-Block payload was received; a 4.02 (Bad
// Option) then also tells that the peer does not know a Q-Block option, which
// is critical (RFC 7252 §5.4.1, RFC 9177 §4.1), so its error matches
// ErrQBlockUnsupported too. A peer that already sent Q-Block2 payloads does
// support Q-Block.
func partialBlock2Error(code codes.Code, first bool) error {
	err := fmt.Errorf("%w: %v with partial or invalid RFC 7959 Block2", ErrInvalidOptionBlock2, code)
	if first && code == codes.BadOption {
		return errors.Join(ErrQBlockUnsupported, err)
	}
	return err
}

func (s *q2BodyReceiver[C]) unblocked(response *pool.Message) (*pool.Message, error) {
	partial := partialBlock2(response)
	if !partial && (s.registrationTerminal(response) ||
		response.Code() >= codes.BadRequest && response.Code() != codes.BadOption) {
		response.SetToken(s.req.Token())
		return response, nil
	}

	code := response.Code()
	s.b.cc.ReleaseMessage(response)
	first := s.assembly == nil && !s.abandoned
	if partial {
		return nil, partialBlock2Error(code, first)
	}
	if first {
		return nil, ErrQBlockUnsupported
	}
	return nil, ErrInvalidOptionBlock2
}

func (s *q2BodyReceiver[C]) registrationTerminal(response *pool.Message) bool {
	observe, err := s.req.Observe()
	return err == nil && observe == 0 && !response.HasOption(message.Observe) &&
		bytes.Equal(response.Token(), s.req.Token()) && response.Code() >= codes.Created &&
		q2StartsRepresentation(response)
}

func q2StartsRepresentation(response *pool.Message) bool {
	if !response.HasOption(message.QBlock2) {
		return true
	}
	value, err := response.GetOptionUint32(message.QBlock2)
	if err != nil {
		return false
	}
	_, num, _, err := DecodeQBlockOption(value)
	return err == nil && num == 0
}

func qMissingSet(missing []uint32, maxPayloads int64) []int64 {
	if len(missing) == 0 {
		return nil
	}
	set := int64(missing[0]) / maxPayloads
	var nums []int64
	for _, num := range missing {
		if int64(num)/maxPayloads != set {
			break
		}
		nums = append(nums, int64(num))
	}
	return nums
}
