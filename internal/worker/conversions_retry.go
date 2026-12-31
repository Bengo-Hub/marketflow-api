package worker

import (
	"context"
	"errors"
	"io"
	"net"

	"go.uber.org/zap"
)

// A conversion that Meta, Google or TikTok could not take in that second was logged and lost. Now it
// stays in the queue and is sent again within about 16 minutes (consumerRetryDelays). All three count
// one id once: Meta and TikTok by event_id for 48 hours ("Handling Duplicate Pixel and Conversions API
// Events", "About Event Deduplication"), Google by transactionId (Data Manager "events.ingest"), all
// read 2026-12-31. So a platform that already has it counts it once.

// send gives the conversion to every platform of the business. One platform's failure never holds up
// the others. The error is the failures that may pass; a refusal is logged and final.
func (h *ConversionsHandler) send(ctx context.Context, ev *ConversionEvent) error {
	var later []error
	for _, p := range []struct {
		name string
		to   func(context.Context, *ConversionEvent) error
	}{
		{"meta", h.dispatchMetaCAPI},
		{"google", h.dispatchGoogleAdsConversion},
		{"tiktok", h.dispatchTikTokEvent}, // conversions_tiktok.go
	} {
		err := p.to(ctx, ev)
		if err == nil {
			continue
		}
		// Without an id a second sending would count twice.
		if ev.ConversionID != "" && mayWorkLater(err) {
			later = append(later, err)
			continue
		}
		h.logger.Warn("conversion not taken", zap.String("platform", p.name), zap.String("tenant", ev.TenantID),
			zap.String("event", ev.EventName), zap.Error(err))
	}
	return errors.Join(later...)
}

// mayWorkLater tells a failure that can pass (no answer, a busy or failing server) from a refusal. In
// a joined error one that can pass is enough.
func mayWorkLater(err error) bool {
	if err == nil {
		return false
	}
	switch e := err.(type) { //nolint:errorlint // walks the chain itself
	case interface{ Retryable() bool }:
		return e.Retryable()
	case interface{ Unwrap() []error }:
		for _, one := range e.Unwrap() {
			if mayWorkLater(one) {
				return true
			}
		}
		return false
	case net.Error:
		return true
	case interface{ Unwrap() error }:
		return mayWorkLater(e.Unwrap())
	}
	return err == context.Canceled || err == io.EOF || err == io.ErrUnexpectedEOF //nolint:errorlint // the end of the chain
}
