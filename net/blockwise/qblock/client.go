package qblock

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
)

type q1BodySender[C Client] struct {
	b               *Engine[C]
	request         *pool.Message
	sender          *Sender
	exchange        Exchange
	tag             []byte
	size            uint32
	szx             SZX
	blockCount      int64
	attempts        map[int64]int
	sentRequests    int
	next            int64
	retries         int
	pendingRecovery []int64
	delay           time.Duration
	deadline        time.Time
}

// DoQBlock1 sends payload sets without waiting for individual NON responses.
// CON payloads retain the transport's normal ACK and retransmission machinery.
func (b *Engine[C]) DoQBlock1(r *pool.Message, szx SZX, maxBodySize int64,
	_ func(*pool.Message) (*pool.Message, error),
) (*pool.Message, error) {
	if !qBodyMethod(r.Code()) || r.Body() == nil {
		return nil, errors.New("Q-Block1 requires a request body")
	}
	size, err := r.BodySize()
	if err != nil {
		return nil, fmt.Errorf("cannot get size of payload: %w", err)
	}
	if size < 0 || size > maxBodySize || size > int64(^uint32(0)) {
		return nil, ErrQBlockTooLarge
	}
	sender, err := NewSender(r.Body(), szx, size)
	if err != nil {
		return nil, err
	}
	transport, ok := any(b.cc).(Transport)
	if !ok {
		return nil, errors.New("Q-Block burst transport is unavailable")
	}
	exchange, err := transport.OpenQBlockExchange(r.Context(), r.Token())
	if err != nil {
		return nil, err
	}
	defer exchange.Close()
	tag, tagErr := r.RequestTag()
	if tagErr != nil {
		tag, err = message.GetToken()
		if err != nil {
			return nil, err
		}
	}
	s := &q1BodySender[C]{
		b: b, request: r, sender: sender, exchange: exchange, tag: tag,
		size: uint32(size), szx: szx, blockCount: max(int64(1), (size+szx.Size()-1)/szx.Size()),
		attempts: make(map[int64]int), delay: b.config.nonDelay(),
	}
	if r.Type() == message.Confirmable {
		s.delay = 0
	}
	return s.run()
}

func (s *q1BodySender[C]) sendBlock(num int64) error {
	if num < 0 || num >= s.blockCount {
		return fmt.Errorf("Q-Block1 recovery NUM %d: %w", num, ErrQBlockInvalidNUM)
	}
	if s.attempts[num] > s.b.config.NonMaxRetransmit {
		return fmt.Errorf("Q-Block1 NUM %d: %w", num, ErrQBlockRecoveryExhausted)
	}
	s.attempts[num]++
	payload, more, err := s.sender.Block(num)
	if err != nil {
		return err
	}
	value, _ := EncodeQBlockOption(s.szx, num, more)
	part := s.b.cloneMessage(s.request)
	defer s.b.cc.ReleaseMessage(part)
	// For an Observe registration or deregistration, a server of this library
	// takes the token of the payload with NUM 0 for the token of the
	// observation, a convention RFC 9177 does not set: a retransmitted first
	// payload keeps it.
	if s.sentRequests > 0 && (num != 0 || !s.request.HasOption(message.Observe)) {
		token, tokenErr := s.exchange.NewToken()
		if tokenErr != nil {
			return tokenErr
		}
		part.SetToken(token)
	}
	s.sentRequests++
	part.Remove(message.Block1)
	part.Remove(message.Block2)
	part.SetOptionUint32(message.QBlock1, value)
	q2, _ := EncodeQBlockOption(s.responseSZX(), 0, true)
	part.SetOptionUint32(message.QBlock2, q2)
	part.SetOptionUint32(message.Size1, s.size)
	if tagErr := part.SetRequestTag(s.tag); tagErr != nil {
		return tagErr
	}
	part.SetBody(bytes.NewReader(payload))
	return sendRequest(s.exchange, part, s.sentRequests > 1)
}

// responseSZX returns the block size to ask for the response and notifications:
// that of the upload, or the smaller one that the request asks for, as its
// observation takes no larger blocks.
func (s *q1BodySender[C]) responseSZX() SZX {
	value, err := s.request.GetOptionUint32(message.QBlock2)
	if err != nil {
		return s.szx
	}
	szx, _, _, err := DecodeQBlockOption(value)
	if err != nil {
		return s.szx
	}
	return min(s.szx, szx)
}

// sendRequest sends part, a request of the body of exchange. later tells that
// it follows another request of the body: an error of part then does not wrap
// client.RequestNotSentError, as the request of the caller may have reached the
// server even when part was not sent.
func sendRequest(exchange Exchange, part *pool.Message, later bool) error {
	err := exchange.Send(part)
	if later {
		return requestnotsent.MaybeSent(err)
	}
	return err
}

func (s *q1BodySender[C]) send(nums []int64) error {
	for _, num := range nums {
		if err := s.sendBlock(num); err != nil {
			return err
		}
	}
	return nil
}

func (s *q1BodySender[C]) sendSet() error {
	last := s.b.config.setLast(s.next, s.blockCount)
	nums := make([]int64, 0, s.b.config.MaxPayloads)
	for num := s.next; num <= last; num++ {
		nums = append(nums, num)
	}
	s.next = last + 1
	return s.send(nums)
}

// timeout recovers after receiveErr: only an expired receive deadline sends
// payloads again, at most NON_MAX_RETRANSMIT times (RFC 9177 section 7.2);
// any other error, such as a closed exchange, ends the transfer, as for
// Q-Block2.
func (s *q1BodySender[C]) timeout(receiveErr error) error {
	if s.request.Context().Err() != nil {
		return s.request.Context().Err()
	}
	if !errors.Is(receiveErr, context.DeadlineExceeded) {
		return receiveErr
	}
	switch {
	case len(s.pendingRecovery) > 0:
		if s.retries >= s.b.config.NonMaxRetransmit {
			return fmt.Errorf("Q-Block1 missing payload: %w: %w", ErrQBlockRecoveryExhausted, receiveErr)
		}
		s.retries++
		return timeoutSendError("Q-Block1 missing payload", s.send(s.pendingRecovery), receiveErr)
	case s.next < s.blockCount:
		return s.sendSet()
	case s.retries >= s.b.config.NonMaxRetransmit:
		return fmt.Errorf("Q-Block1 final response: %w: %w", ErrQBlockRecoveryExhausted, receiveErr)
	default:
		s.retries++
		return timeoutSendError("Q-Block1 final response", s.send([]int64{s.blockCount - 1}), receiveErr)
	}
}

// timeoutSendError keeps receiveErr in the error of a send after a timeout
// that stops on the payload limit, so that the error wraps the deadline as
// the other limits reached by a timeout do.
func timeoutSendError(step string, err, receiveErr error) error {
	if errors.Is(err, ErrQBlockRecoveryExhausted) {
		return fmt.Errorf("%s: %w: %w", step, err, receiveErr)
	}
	return err
}

func (s *q1BodySender[C]) continuation(response *pool.Message) (bool, error) {
	num, valid := q1ContinueNUM(response)
	s.b.cc.ReleaseMessage(response)
	if !valid {
		return false, nil
	}
	wasRecovering := len(s.pendingRecovery) > 0
	if wasRecovering && num >= s.pendingRecovery[len(s.pendingRecovery)-1] {
		s.pendingRecovery = nil
		s.retries = 0
	}
	if wasRecovering && len(s.pendingRecovery) == 0 && s.next < s.blockCount {
		s.deadline = time.Now().Add(s.delay)
		return false, nil
	}
	if num != s.next-1 || s.next >= s.blockCount {
		return false, nil
	}
	return true, s.sendSet()
}

func q1ContinueNUM(response *pool.Message) (int64, bool) {
	value, err := response.GetOptionUint32(message.QBlock1)
	if err != nil {
		return 0, false
	}
	_, num, _, decodeErr := DecodeQBlockOption(value)
	return num, decodeErr == nil
}

func (s *q1BodySender[C]) missing(response *pool.Message) error {
	format, formatErr := response.ContentFormat()
	report, readErr := readQBody(response)
	// Released before send, which may wait for the ACK of a payload.
	s.b.cc.ReleaseMessage(response)
	if formatErr != nil || readErr != nil || format != message.AppMissingBlocksCBORSeq {
		return errors.New("invalid Q-Block1 missing-block report")
	}
	missing, err := parseQBlock1MissingReport(report, s.blockCount)
	if err != nil {
		return err
	}
	// A new report is progress: the recovery of its payloads has its own
	// NON_MAX_RETRANSMIT tries.
	s.pendingRecovery = missing
	s.retries = 0
	return s.send(s.pendingRecovery)
}

func parseQBlock1MissingReport(report []byte, blockCount int64) ([]int64, error) {
	missing, err := DecodeMissingBlocks(nil, report)
	if err != nil || len(missing) > q1MaxTrackedBlocks {
		return nil, errors.New("invalid Q-Block1 missing-block sequence")
	}
	nums := make([]int64, len(missing))
	for i, num := range missing {
		if int64(num) >= blockCount {
			return nil, errors.New("invalid Q-Block1 missing-block sequence")
		}
		nums[i] = int64(num)
	}
	return nums, nil
}

func (s *q1BodySender[C]) final(response *pool.Message) (*pool.Message, error) {
	if !response.HasOption(message.QBlock2) {
		code := response.Code()
		switch {
		case partialBlock2(response):
			s.b.cc.ReleaseMessage(response)
			return nil, partialBlock2Error(code, true)
		case code == codes.BadOption:
			s.b.cc.ReleaseMessage(response)
			return nil, ErrQBlockUnsupported
		}
		response.SetToken(s.request.Token())
		return response, nil
	}
	request := s.b.cloneMessage(s.request)
	defer s.b.cc.ReleaseMessage(request)
	request.SetOptionUint32(message.Size1, s.size)
	if err := request.SetRequestTag(s.tag); err != nil {
		s.b.cc.ReleaseMessage(response)
		return nil, err
	}
	return s.b.ReceiveQBlock2(request, s.szx, s.exchange, response)
}

func (s *q1BodySender[C]) receive() (*pool.Message, error) {
	return receiveQBlockResponseTo(s.request, s.exchange, s.deadline, s.b.cc.ReleaseMessage,
		isLateNotificationTo(s.request))
}

func (s *q1BodySender[C]) run() (*pool.Message, error) {
	if err := s.sendSet(); err != nil {
		return nil, err
	}
	if s.request.Type() == message.Confirmable {
		if err := s.sendRemaining(); err != nil {
			return nil, err
		}
	}
	s.deadline = time.Now().Add(s.delay)
	if s.next == s.blockCount {
		s.deadline = time.Now().Add(s.b.config.NonReceiveTimeout + time.Second)
	}
	return s.runResponses()
}

func (s *q1BodySender[C]) sendRemaining() error {
	for s.next < s.blockCount {
		if err := s.sendSet(); err != nil {
			return err
		}
	}
	return nil
}

func (s *q1BodySender[C]) runResponses() (*pool.Message, error) {
	for {
		final, done, again, err := s.processResponse()
		if err != nil {
			return nil, err
		}
		if done {
			return final, nil
		}
		if again {
			continue
		}
		s.updateDeadline()
	}
}

func (s *q1BodySender[C]) processResponse() (*pool.Message, bool, bool, error) {
	response, receiveErr := s.receive()
	if receiveErr != nil {
		return nil, false, false, s.timeout(receiveErr)
	}
	return s.handleResponse(response)
}

func (s *q1BodySender[C]) handleResponse(response *pool.Message) (*pool.Message, bool, bool, error) {
	switch response.Code() {
	case codes.Continue:
		advance, err := s.continuation(response)
		return nil, false, !advance, err
	case codes.RequestEntityIncomplete:
		format, formatErr := response.ContentFormat()
		if formatErr != nil || format != message.AppMissingBlocksCBORSeq {
			final, err := s.final(response)
			return final, true, false, err
		}
		if err := s.missing(response); err != nil {
			return nil, false, false, err
		}
		return nil, false, false, nil
	default:
		final, err := s.final(response)
		return final, true, false, err
	}
}

func (s *q1BodySender[C]) updateDeadline() {
	wait := s.delay
	if s.next == s.blockCount || len(s.pendingRecovery) > 0 {
		wait = (s.b.config.NonReceiveTimeout + time.Second) << s.retries
	}
	s.deadline = time.Now().Add(wait)
}

func readQBody(r *pool.Message) ([]byte, error) {
	if r.Body() == nil {
		return nil, nil
	}
	body := r.Body()
	if _, err := body.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(body)
	_, seekErr := body.Seek(0, io.SeekStart)
	if err != nil {
		return nil, err
	}
	return data, seekErr
}
