package worker

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/platform/reqid"
)

// How each handler's JetStream consumer runs: one message at a time, a message kept alive while it
// is worked on, a panic treated as a failure, retries spread out, a consumer the server dropped made
// again, and a drain on shutdown.

const (
	consumerMaxDeliver = 5
	consumerAckWait    = 2 * time.Minute
	// consumerProgressEvery tells the server a message is still being worked on, so a handler
	// slower than consumerAckWait is not given the same message a second time.
	consumerProgressEvery = 30 * time.Second
	// consumerHandleLimit ends one delivery's context: the longest an autopilot run may take.
	consumerHandleLimit = 10 * time.Minute
	// consumerStuckAfter is when a handler that ignores its ended context counts as stuck. Its
	// consumer gets no further messages, so the health check fails and the pod starts again.
	consumerStuckAfter = consumerHandleLimit + 5*time.Minute
)

// consumerRetryDelays spread a failing message's retries over about 16 minutes. An immediate
// Nak would spend every delivery within seconds while a downstream (marketflow-ai, Ollama,
// Meta) is briefly down, and the message would be lost for an outage that heals in a minute.
var consumerRetryDelays = []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute, 10 * time.Minute}

// consumerRestartWait and consumerRestartMax space the attempts to make a dropped consumer again.
var (
	consumerRestartWait = 5 * time.Second
	consumerRestartMax  = 5 * time.Minute
)

// retryDelay is the wait before redelivering a message that failed on delivery n (1-based).
func retryDelay(n uint64) time.Duration {
	i := min(max(int(n), 1), len(consumerRetryDelays)) - 1
	return consumerRetryDelays[i]
}

// spread moves d by up to a fifth either way, so messages that failed together do not all come
// back in the same second to a service that is only just recovering.
func spread(d time.Duration) time.Duration {
	return time.Duration(float64(d) * (0.8 + 0.4*rand.Float64()))
}

// consumerState is one consumer as the health check and the shutdown see it.
type consumerState struct {
	cc jetstream.ConsumeContext
	// busySince is when the message being handled arrived; zero while idle.
	busySince time.Time
	down      bool
}

// consumerSet is the registry's running consumers, by durable name.
type consumerSet struct {
	mu       sync.Mutex
	byName   map[string]*consumerState
	draining bool
}

func (s *consumerSet) with(durable string, fn func(*consumerState)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byName == nil {
		s.byName = map[string]*consumerState{}
	}
	st := s.byName[durable]
	if st == nil {
		st = &consumerState{}
		s.byName[durable] = st
	}
	fn(st)
}

func (s *consumerSet) isDraining() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.draining
}

// RegisterAll binds each handler to its JetStream consumer on the subject's owning stream. Handlers
// get ctx, so it must outlive Drain. A consumer the server drops later is made again.
func (r *Registry) RegisterAll(ctx context.Context, js jetstream.JetStream) error {
	for _, h := range r.handlers {
		cc, err := r.consume(ctx, js, h)
		if err != nil {
			return fmt.Errorf("consumer %s: %w", h.Durable(), err)
		}
		go r.keepConsuming(ctx, js, h, cc)
	}
	return nil
}

func (r *Registry) consume(ctx context.Context, js jetstream.JetStream, h Handler) (jetstream.ConsumeContext, error) {
	cons, err := js.CreateOrUpdateConsumer(ctx, r.streamFor(h.Subject()), jetstream.ConsumerConfig{
		Durable:       h.Durable(),
		FilterSubject: h.Subject(),
		AckPolicy:     jetstream.AckExplicitPolicy,
		MaxDeliver:    consumerMaxDeliver,
		AckWait:       consumerAckWait,
	})
	if err != nil {
		return nil, err
	}
	cc, err := cons.Consume(func(msg jetstream.Msg) { r.deliver(ctx, h, msg) },
		// The next message is asked for when this one is done. The default fetches 500 ahead, and the
		// ones waiting behind a slow handler pass their AckWait and are delivered twice.
		jetstream.PullMaxMessages(1),
		jetstream.ConsumeErrHandler(func(_ jetstream.ConsumeContext, err error) {
			r.logger.Warn("consumer error", zap.String("durable", h.Durable()), zap.Error(err))
		}))
	if err != nil {
		return nil, err
	}
	r.consumers.with(h.Durable(), func(st *consumerState) { st.cc, st.down = cc, false })
	return cc, nil
}

// keepConsuming makes the consumer again when it ends on its own (deleted on the server, the stream
// made again), with a growing wait. Without this the subject would go unread until the next deploy.
func (r *Registry) keepConsuming(ctx context.Context, js jetstream.JetStream, h Handler, cc jetstream.ConsumeContext) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-cc.Closed():
		}
		if r.consumers.isDraining() {
			return
		}
		r.consumers.with(h.Durable(), func(st *consumerState) { st.down = true })
		r.logger.Error("consumer stopped, making it again", zap.String("durable", h.Durable()), zap.String("subject", h.Subject()))
		for wait := consumerRestartWait; ; wait = min(wait*2, consumerRestartMax) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(spread(wait)):
			}
			if r.consumers.isDraining() {
				return
			}
			next, err := r.consume(ctx, js, h)
			if err == nil {
				cc = next
				r.logger.Info("consumer running again", zap.String("durable", h.Durable()))
				break
			}
			r.logger.Error("consumer not made again yet", zap.String("durable", h.Durable()), zap.Error(err))
		}
	}
}

// deliver runs the handler on one message and settles it.
func (r *Registry) deliver(ctx context.Context, h Handler, msg jetstream.Msg) {
	r.consumers.with(h.Durable(), func(st *consumerState) { st.busySince = time.Now() })
	defer r.consumers.with(h.Durable(), func(st *consumerState) { st.busySince = time.Time{} })

	hctx, cancel := context.WithTimeout(reqid.WithEvent(ctx, msg.Headers(), msg.Data()), consumerHandleLimit)
	defer cancel()
	stop := keepInProgress(hctx, msg, consumerProgressEvery)
	err := handleSafely(hctx, h, msg)
	stop()

	// A poison message was already ended by dropPoison: settling it again would redeliver it.
	if errors.Is(err, errPoisonDropped) {
		return
	}
	if err == nil {
		_ = msg.Ack()
		return
	}
	delivered := uint64(1)
	if md, merr := msg.Metadata(); merr == nil && md != nil {
		delivered = md.NumDelivered
	}
	fields := []zap.Field{zap.String("subject", msg.Subject()), zap.String("durable", h.Durable()),
		zap.Uint64("delivered", delivered), zap.Error(err)}
	if delivered >= consumerMaxDeliver {
		// Out of retries: say so loudly instead of letting the server drop it quietly.
		r.logger.Error("handler failed on the last delivery; message dropped", fields...)
		if ff, ok := h.(finalFailureRecorder); ok {
			ff.OnFinalFailure(ctx, msg)
		}
		_ = msg.Term()
		return
	}
	delay := spread(retryDelay(delivered))
	r.logger.Warn("handler error, retrying later", append(fields, zap.Duration("retry_in", delay))...)
	_ = msg.NakWithDelay(delay)
}

// handleSafely turns a panic in the handler into an error, so one bad message is retried and then
// dropped like any other failure instead of ending the worker and all its jobs.
func handleSafely(ctx context.Context, h Handler, msg jetstream.Msg) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("handler panicked: %v\n%s", p, debug.Stack())
		}
	}()
	return h.Handle(ctx, msg)
}

// keepInProgress resets the message's AckWait now and then until stop is called or ctx ends.
func keepInProgress(ctx context.Context, msg jetstream.Msg, every time.Duration) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				_ = msg.InProgress() // an error means the handler settled it itself
			}
		}
	}()
	return cancel
}

// Drain stops taking messages and waits up to d for the ones being handled. It names the consumers
// still busy then; their messages are redelivered after consumerAckWait.
func (r *Registry) Drain(d time.Duration) []string {
	r.consumers.mu.Lock()
	r.consumers.draining = true
	running := map[string]jetstream.ConsumeContext{}
	for name, st := range r.consumers.byName {
		if st.cc != nil && !st.down {
			running[name] = st.cc
		}
	}
	r.consumers.mu.Unlock()

	for _, cc := range running {
		cc.Drain()
	}
	limit, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	var busy []string
	for name, cc := range running {
		select {
		case <-cc.Closed():
		case <-limit.Done():
			select {
			case <-cc.Closed(): // done too: both were ready
			default:
				busy = append(busy, name)
			}
		}
	}
	slices.Sort(busy)
	return busy
}

// ConsumerHealth is the consumers' part of the health check.
type ConsumerHealth struct {
	Running int `json:"running"`
	// Down are the consumers the server dropped that are not made again yet.
	Down []string `json:"down,omitempty"`
	// Stuck are the consumers whose handler has run past consumerStuckAfter.
	Stuck []string `json:"stuck,omitempty"`
}

// Health reports the consumers at now.
func (r *Registry) Health(now time.Time) ConsumerHealth {
	r.consumers.mu.Lock()
	defer r.consumers.mu.Unlock()
	var out ConsumerHealth
	for name, st := range r.consumers.byName {
		switch {
		case st.down:
			out.Down = append(out.Down, name)
		case !st.busySince.IsZero() && now.Sub(st.busySince) > consumerStuckAfter:
			out.Stuck = append(out.Stuck, name)
		default:
			out.Running++
		}
	}
	slices.Sort(out.Down)
	slices.Sort(out.Stuck)
	return out
}
