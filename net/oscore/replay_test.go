package oscore

import (
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
)

func TestReplayWindowSlidingAndAuthentication(t *testing.T) {
	window, err := NewReplayWindow(4)
	if err != nil {
		t.Fatal(err)
	}
	if err := window.Accept(10, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	authErr := errors.New("authentication failed")
	if err := window.Accept(12, func() error { return authErr }); !errors.Is(err, authErr) {
		t.Fatalf("failed authentication error = %v", err)
	}
	if err := window.Accept(12, func() error { return nil }); err != nil {
		t.Fatalf("failed authentication consumed sequence: %v", err)
	}
	if err := window.Accept(10, func() error { return nil }); !errors.Is(err, ErrReplay) {
		t.Fatalf("duplicate sequence error = %v", err)
	}
	if err := window.Accept(9, func() error { return nil }); err != nil {
		t.Fatalf("in-window out-of-order sequence error = %v", err)
	}
	if err := window.Accept(8, func() error { return nil }); !errors.Is(err, ErrReplay) {
		t.Fatalf("stale sequence error = %v", err)
	}
}

func TestReplayWindowRecoveryRejectsAllOlderSequences(t *testing.T) {
	window, err := NewReplayWindow(4)
	if err != nil {
		t.Fatal(err)
	}
	if err := window.acceptRecovery(10, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	for _, sequence := range []uint64{7, 8, 9, 10} {
		if err := window.Accept(sequence, func() error { return nil }); !errors.Is(err, ErrReplay) {
			t.Errorf("Accept(%d) after recovery error = %v, want ErrReplay", sequence, err)
		}
	}
	if err := window.Accept(11, func() error { return nil }); err != nil {
		t.Fatalf("Accept fresh sequence after recovery: %v", err)
	}
}

func TestReplayWindowRecoveryFailureDoesNotSeedState(t *testing.T) {
	window, err := NewReplayWindow(4)
	if err != nil {
		t.Fatal(err)
	}
	verifyErr := errors.New("invalid recovery authentication")
	if err := window.acceptRecovery(10, func() error { return verifyErr }); !errors.Is(err, verifyErr) {
		t.Fatalf("recovery error = %v, want %v", err, verifyErr)
	}
	if err := window.Accept(1, func() error { return nil }); err != nil {
		t.Fatalf("normal acceptance after failed recovery: %v", err)
	}
	if err := window.Accept(10, func() error { return nil }); err != nil {
		t.Fatalf("failed recovery changed replay window: %v", err)
	}
}

func TestReplayWindowRecoveryKeepsOnlyChallengedSequences(t *testing.T) {
	for _, size := range []uint8{1, 4, 64} {
		t.Run(fmt.Sprintf("size %d", size), func(t *testing.T) {
			testRecoveryKeepsOnlyChallengedSequences(t, size)
		})
	}
}

func testRecoveryKeepsOnlyChallengedSequences(t *testing.T, size uint8) {
	t.Helper()
	window, err := NewReplayWindow(size)
	if err != nil {
		t.Fatal(err)
	}
	succeed := func() error { return nil }
	verifyErr := errors.New("invalid recovery authentication")
	if err := window.acceptRecovery(200, func() error { return verifyErr }); !errors.Is(err, verifyErr) {
		t.Fatalf("recovery error = %v, want %v", err, verifyErr)
	}
	for _, sequence := range []uint64{10, 100, 20, 98} {
		// Recorded as challenged, or already too old for the window.
		if err := window.Accept(sequence, succeed); err != nil && !errors.Is(err, ErrReplay) {
			t.Fatalf("record of challenged sequence %d: %v", sequence, err)
		}
	}
	if err := window.acceptRecovery(5, succeed); err != nil {
		t.Fatalf("recovery older than the challenged sequences: %v", err)
	}
	for _, sequence := range []uint64{4, 5, 10, 20, 98, 100} {
		if err := window.Accept(sequence, succeed); !errors.Is(err, ErrReplay) {
			t.Errorf("Accept(%d) after recovery error = %v, want ErrReplay", sequence, err)
		}
	}
	if err := window.Accept(99, succeed); size > 1 && err != nil {
		t.Errorf("Accept of a sequence that was never challenged: %v", err)
	}
	if err := window.Accept(101, succeed); err != nil {
		t.Errorf("window moved by a sequence that failed authentication: %v", err)
	}
}

func TestReplayWindowConcurrentDuplicates(t *testing.T) {
	window, err := NewReplayWindow(32)
	if err != nil {
		t.Fatal(err)
	}
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := window.Accept(7, func() error {
				accepted.Add(1)
				return nil
			})
			if err != nil && !errors.Is(err, ErrReplay) {
				t.Errorf("Accept returned unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()
	if got := accepted.Load(); got != 1 {
		t.Fatalf("authenticated %d copies, want exactly one", got)
	}
}

type testReplayWindowStore struct {
	state             ReplayWindowState
	loadErr           error
	saveErr           error
	commitOnSaveError bool
}

func (s *testReplayWindowStore) Load() (ReplayWindowState, error) {
	return s.state, s.loadErr
}

func (s *testReplayWindowStore) Save(state ReplayWindowState) error {
	if s.saveErr != nil {
		if s.commitOnSaveError {
			s.state = state
			s.commitOnSaveError = false
		}
		return s.saveErr
	}
	s.state = state
	return nil
}

type testReplayWindowHighWaterStore struct {
	testReplayWindowStore
	highWater        uint64
	highWaterSet     bool
	loadHighWaterErr error
	saveHighWaterErr error
	saveAttempts     int
	commitOnError    bool
}

type testReplayWindowHighWaterMarginStore struct {
	*testReplayWindowHighWaterStore
	margin uint64
}

func (s *testReplayWindowHighWaterMarginStore) ReplayWindowHighWaterMargin() uint64 {
	return s.margin
}

func (s *testReplayWindowHighWaterStore) LoadHighWater() (uint64, bool, error) {
	if s.loadHighWaterErr != nil {
		return 0, false, s.loadHighWaterErr
	}
	return s.highWater, s.highWaterSet, nil
}

func (s *testReplayWindowHighWaterStore) SaveHighWater(highWater uint64) error {
	s.saveAttempts++
	if s.saveHighWaterErr != nil {
		if s.commitOnError {
			s.highWater = highWater
			s.highWaterSet = true
			s.commitOnError = false
		}
		return s.saveHighWaterErr
	}
	s.highWater = highWater
	s.highWaterSet = true
	return nil
}

func (s *testReplayWindowHighWaterStore) restart(t *testing.T, size uint8) *ReplayWindow {
	t.Helper()
	state, highWaterSet, err := loadReplayState(s, size)
	if err != nil {
		t.Fatalf("load replay state after restart: %v", err)
	}
	window, err := newReplayWindow(size, state, s, highWaterSet)
	if err != nil {
		t.Fatalf("create replay window after restart: %v", err)
	}
	return window
}

func TestReplayWindowHighWaterSaveFailureReconcilesPersistedMark(t *testing.T) {
	saveErr := errors.New("high-water write reported failure")
	store := &testReplayWindowHighWaterStore{}
	window, err := newReplayWindow(4, ReplayWindowState{}, store, false)
	if err != nil {
		t.Fatal(err)
	}
	if acceptErr := window.Accept(0, func() error { return nil }); acceptErr != nil {
		t.Fatal(acceptErr)
	}
	store.saveHighWaterErr = saveErr
	store.commitOnError = true
	if err := window.Accept(300, func() error { return nil }); !errors.Is(err, saveErr) {
		t.Fatalf("persistence error = %v, want %v", err, saveErr)
	}
	if !store.highWaterSet {
		t.Fatal("test store did not commit the high-water mark")
	}

	restarted := store.restart(t, 4)
	if err := restarted.Accept(0, func() error { return nil }); !errors.Is(err, ErrReplay) {
		t.Fatalf("replayed previously accepted sequence after restart error = %v, want ErrReplay", err)
	}
	if err := restarted.Accept(300, func() error { return nil }); !errors.Is(err, ErrReplay) {
		t.Fatalf("replayed sequence covered by persisted mark error = %v, want ErrReplay", err)
	}
}

func TestReplayWindowHighWaterSaveAndReconcileFailureRetryPersistence(t *testing.T) {
	store := &testReplayWindowHighWaterStore{}
	window, err := newReplayWindow(4, ReplayWindowState{}, store, false)
	if err != nil {
		t.Fatal(err)
	}
	if acceptErr := window.Accept(0, func() error { return nil }); acceptErr != nil {
		t.Fatal(acceptErr)
	}
	previouslyAccepted := store.highWater

	saveErr := errors.New("high-water write failed")
	loadErr := errors.New("high-water load failed")
	store.saveHighWaterErr = saveErr
	store.loadHighWaterErr = loadErr
	err = window.Accept(300, func() error { return nil })
	if !errors.Is(err, saveErr) {
		t.Fatalf("save failure = %v, want %v", err, saveErr)
	}
	if !errors.Is(err, loadErr) {
		t.Fatalf("reconcile failure = %v, want %v", err, loadErr)
	}

	store.saveHighWaterErr = nil
	store.loadHighWaterErr = nil
	attemptsBeforeRetry := store.saveAttempts
	if err := window.Accept(301, func() error { return nil }); err != nil {
		t.Fatalf("accept sequence after persistence failure: %v", err)
	}
	if store.saveAttempts != attemptsBeforeRetry+1 {
		t.Fatalf("high-water save attempts = %d, want %d", store.saveAttempts, attemptsBeforeRetry+1)
	}
	if store.highWater <= previouslyAccepted {
		t.Fatalf("persisted high-water mark = %d, want greater than %d", store.highWater, previouslyAccepted)
	}

	restarted := store.restart(t, 4)
	if err := restarted.Accept(0, func() error { return nil }); !errors.Is(err, ErrReplay) {
		t.Fatalf("replayed previously accepted sequence after restart error = %v, want ErrReplay", err)
	}
	if err := restarted.Accept(301, func() error { return nil }); !errors.Is(err, ErrReplay) {
		t.Fatalf("replayed retried sequence after restart error = %v, want ErrReplay", err)
	}
}

func TestReplayWindowRejectsInvalidHighWaterMarginProvider(t *testing.T) {
	for _, test := range []struct {
		name   string
		margin uint64
	}{
		{name: "zero", margin: 0},
		{name: "above maximum", margin: MaxReplayHighWaterMargin + 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &testReplayWindowHighWaterMarginStore{
				testReplayWindowHighWaterStore: &testReplayWindowHighWaterStore{},
				margin:                         test.margin,
			}
			window, err := newReplayWindow(4, ReplayWindowState{}, store, false)
			if window != nil {
				t.Fatal("newReplayWindow returned a window for an invalid margin")
			}
			if !errors.Is(err, ErrInvalidReplayState) {
				t.Fatalf("newReplayWindow error = %v, want ErrInvalidReplayState", err)
			}
			if store.saveAttempts != 0 {
				t.Fatalf("SaveHighWater attempts = %d, want 0", store.saveAttempts)
			}
		})
	}
}

func TestReplayWindowStoreRestoresState(t *testing.T) {
	store := &testReplayWindowStore{}
	window, err := newReplayWindow(4, store.state, store, false)
	if err != nil {
		t.Fatal(err)
	}
	if acceptErr := window.Accept(9, func() error { return nil }); acceptErr != nil {
		t.Fatal(acceptErr)
	}

	restarted, err := newReplayWindow(4, store.state, store, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Accept(9, func() error { return nil }); !errors.Is(err, ErrReplay) {
		t.Fatalf("replayed sequence after restart error = %v, want ErrReplay", err)
	}
}

func TestReplayWindowStoreFailureDoesNotAdvanceWindow(t *testing.T) {
	saveErr := errors.New("storage unavailable")
	store := &testReplayWindowStore{saveErr: saveErr}
	window, err := newReplayWindow(4, store.state, store, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := window.Accept(9, func() error { return nil }); !errors.Is(err, saveErr) ||
		!errors.Is(err, ErrInternalProcessing) {
		t.Fatalf("persistence error = %v, want wrapped %v and ErrInternalProcessing", err, saveErr)
	}

	store.saveErr = nil
	if err := window.Accept(9, func() error { return nil }); err != nil {
		t.Fatalf("sequence consumed after persistence failure: %v", err)
	}
}

func TestReplayWindowRecoversLiveStateAfterInterruptedSave(t *testing.T) {
	saveErr := errors.New("guard write failed after transaction journal")
	store := &testReplayWindowStore{
		state: ReplayWindowState{
			HighestSequence: 0,
			Bitmap:          1,
			Started:         true,
			WindowSize:      4,
		},
		saveErr:           saveErr,
		commitOnSaveError: true,
	}
	window, err := newReplayWindow(4, store.state, store, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := window.Accept(1, func() error { return nil }); !errors.Is(err, saveErr) {
		t.Fatalf("interrupted save error = %v, want %v", err, saveErr)
	}

	store.saveErr = nil
	if err := window.Accept(2, func() error { return nil }); err != nil {
		t.Fatalf("accept next sequence after recovery: %v", err)
	}
	if got, want := store.state, (ReplayWindowState{
		HighestSequence: 2,
		Bitmap:          7,
		Started:         true,
		WindowSize:      4,
	}); got != want {
		t.Fatalf("persisted replay state = %+v, want %+v", got, want)
	}
	if err := window.Accept(1, func() error { return nil }); !errors.Is(err, ErrReplay) {
		t.Fatalf("recovered sequence replay error = %v, want ErrReplay", err)
	}
}

func TestContextLoadsReplayWindowStore(t *testing.T) {
	loadErr := errors.New("storage unavailable")
	cfg := ContextConfig{
		UnsafeVolatileSenderSequence: true,
		MasterSecret:                 []byte("0123456789abcdef"),
		SenderID:                     []byte{1},
		RecipientID:                  []byte{2},
		ReplayWindowStore:            &testReplayWindowStore{loadErr: loadErr},
	}
	if _, err := NewContext(cfg); !errors.Is(err, loadErr) {
		t.Fatalf("context load error = %v, want %v", err, loadErr)
	}

	cfg.ReplayWindowStore = &testReplayWindowStore{
		state: ReplayWindowState{HighestSequence: 4, Bitmap: 2, Started: true},
	}
	if _, err := NewContext(cfg); !errors.Is(err, ErrInvalidReplayState) {
		t.Fatalf("invalid replay state error = %v, want ErrInvalidReplayState", err)
	}
}

// The notifications of a peer take Partial IVs from the same sequence as its
// requests, so it skips some between them for a good reason. All its requests are
// accepted, and the saves stay limited.
func TestReplayWindowAcceptsRequestsOfNotifyingPeer(t *testing.T) {
	const (
		rate          = 10 // requests per second
		notifications = 20 // per request
		seconds       = 120
	)
	for _, margin := range []uint64{16, DefaultReplayHighWaterMargin} {
		t.Run(strconv.FormatUint(margin, 10), func(t *testing.T) {
			peer := newEchoRecoveryContext(t, []byte("client"), []byte("server"), false)
			store := &testReplayWindowHighWaterStore{}
			receiver, err := NewContext(ContextConfig{
				UnsafeVolatileSenderSequence: true,
				MasterSecret:                 []byte("Echo replay recovery"),
				SenderID:                     []byte("server"),
				RecipientID:                  []byte("client"),
				ReplayWindowStore:            &testReplayWindowHighWaterMarginStore{store, margin},
			})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Unix(1_800_000_000, 0)
			receiver.replay.now = func() time.Time { return now }
			for i := range rate * seconds {
				for range notifications {
					if _, err := peer.NextPartialIV(); err != nil {
						t.Fatal(err)
					}
				}
				request, _, err := peer.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{1}})
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := receiver.UnprotectRequest(request); err != nil {
					t.Fatalf("request %d: %v", i, err)
				}
				now = now.Add(time.Second / rate)
			}
			if limit := 5*seconds + 32; store.saveAttempts > limit {
				t.Fatalf("%d saves, want at most %d", store.saveAttempts, limit)
			}
		})
	}
}

// newSkippingWindow returns a window with a high-water store, a clock that the test
// moves, and a function that accepts a sequence.
func newSkippingWindow(t *testing.T, margin uint64) (*testReplayWindowHighWaterStore, *time.Time, *ReplayWindow, func(uint64)) {
	t.Helper()
	store := &testReplayWindowHighWaterStore{}
	window, err := newReplayWindow(4, ReplayWindowState{}, &testReplayWindowHighWaterMarginStore{store, margin}, false)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	window.now = func() time.Time { return now }
	return store, &now, window, func(sequence uint64) {
		t.Helper()
		if err := window.Accept(sequence, func() error { return nil }); err != nil {
			t.Fatalf("accept %d: %v", sequence, err)
		}
		if store.highWater <= sequence {
			t.Fatalf("saved mark %d does not cover the accepted sequence %d", store.highWater, sequence)
		}
	}
}

// A peer that skips past the saved mark with each request cannot cause more than
// some hundred saves before its Partial IVs are used up, and no request is refused.
func TestReplayWindowLimitsSavesOfSkippingPeer(t *testing.T) {
	for _, margin := range []uint64{3, DefaultReplayHighWaterMargin, MaxReplayHighWaterMargin} {
		store, _, window, accept := newSkippingWindow(t, margin)
		for sequence := uint64(0); sequence <= maxPartialIV; sequence = store.highWater {
			accept(sequence)
			if store.saveAttempts > 400 {
				t.Fatalf("margin %d: %d saves up to sequence %d", margin, store.saveAttempts, sequence)
			}
		}
		if store.highWater != maxPartialIV+1 {
			t.Fatalf("margin %d: saved mark %d, want %d", margin, store.highWater, maxPartialIV+1)
		}
		// Nothing that was accepted is accepted again after a restart.
		if err := store.restart(t, 4).Accept(window.highest, func() error { return nil }); !errors.Is(err, ErrReplay) {
			t.Fatalf("margin %d: error after restart = %v, want %v", margin, err, ErrReplay)
		}
	}
}

// Pauses, which let the step go back, do not give a peer more saves than twice the
// budget.
func TestReplayWindowLimitsSavesOfPausingPeer(t *testing.T) {
	for _, pause := range []int{1, 2, 7, 8, 40} {
		store, now, _, accept := newSkippingWindow(t, DefaultReplayHighWaterMargin)
		intervals := 0
		for range 50 {
			for range pause {
				*now = now.Add(replaySkipSaveInterval)
				intervals++
				accept(store.highWater)
			}
			for range 2 * replaySkipSaveBurst {
				accept(store.highWater)
			}
			if store.highWater > maxPartialIV/2 {
				break
			}
		}
		if limit := 2*intervals + 300; store.saveAttempts > limit {
			t.Fatalf("pause %d: %d saves in %d intervals, want at most %d", pause, store.saveAttempts, intervals, limit)
		}
	}
}

// A peer that does not skip, or of which half of the requests are lost, has the
// mark saved one margin ahead, however fast it sends.
func TestReplayWindowKeepsMarginOfConsecutivePeer(t *testing.T) {
	for _, margin := range []uint64{1, 2, 3, 16, 255, DefaultReplayHighWaterMargin, MaxReplayHighWaterMargin} {
		for _, skip := range []uint64{1, 2} {
			if skip > margin {
				continue
			}
			store, _, _, accept := newSkippingWindow(t, margin)
			for sequence := uint64(0); store.saveAttempts < 20*replaySkipSaveBurst; sequence += skip {
				accept(sequence)
				if store.highWater > sequence+margin {
					t.Fatalf("margin %d: saved mark %d at sequence %d", margin, store.highWater, sequence)
				}
			}
		}
	}
}

// When a peer stops to skip, the step goes back to the margin.
func TestReplayWindowSaveStepReturnsToMargin(t *testing.T) {
	const margin = DefaultReplayHighWaterMargin
	store, now, window, accept := newSkippingWindow(t, margin)
	for range 2 * replaySkipSaveBurst {
		accept(store.highWater)
	}
	if store.highWater <= window.highest+margin {
		t.Fatalf("saved mark %d at sequence %d, want it further ahead", store.highWater, window.highest)
	}
	for range 2 * replaySkipSaveBurst {
		*now = now.Add(replaySkipSaveBurst * replaySkipSaveInterval)
		for saves := store.saveAttempts; store.saveAttempts == saves; {
			accept(window.highest + 1)
		}
	}
	if want := window.highest + margin; store.highWater != want {
		t.Fatalf("saved mark %d, want %d", store.highWater, want)
	}
}

// Saves that fail do not move the next mark further ahead.
func TestReplayWindowFailedSaveKeepsStep(t *testing.T) {
	const margin = DefaultReplayHighWaterMargin
	store, _, window, accept := newSkippingWindow(t, margin)
	for range replaySkipSaveBurst {
		accept(store.highWater)
	}
	errSave := errors.New("disk failure")
	store.saveHighWaterErr = errSave
	for range 10 {
		if err := window.Accept(store.highWater, func() error { return nil }); !errors.Is(err, errSave) {
			t.Fatalf("error = %v, want %v", err, errSave)
		}
	}
	store.saveHighWaterErr = nil
	accept(store.highWater)
	if want := window.highest + 2*margin; store.highWater != want {
		t.Fatalf("saved mark %d, want %d", store.highWater, want)
	}
}
