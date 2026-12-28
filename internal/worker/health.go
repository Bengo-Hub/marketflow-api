package worker

import (
	"encoding/json"
	"net/http"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/nats-io/nats.go"
)

// HealthSources is what the worker's health check reads.
type HealthSources struct {
	// NATS is the connection's state.
	NATS      func() nats.Status
	Consumers func(now time.Time) ConsumerHealth
	Jobs      func() []sharedcache.JobStatus
	StartedAt time.Time
}

// workerHealth is the /healthz answer.
type workerHealth struct {
	Status    string         `json:"status"` // ok | degraded | unhealthy
	Service   string         `json:"service"`
	NATS      string         `json:"nats"`
	Consumers ConsumerHealth `json:"consumers"`
	Jobs      int            `json:"jobs"`
	// Restarted are the jobs that panicked and were started again.
	Restarted []sharedcache.JobStatus `json:"restarted_jobs,omitempty"`
	StartedAt time.Time               `json:"started_at"`
}

// HealthHandler answers 503 only for what a restart of the pod repairs: a NATS connection that is
// closed for good, or a consumer whose handler never came back. A NATS outage and a consumer that is
// being made again repair themselves, so they are reported as degraded with a 200: a restart then
// would only drop the work in hand.
func HealthHandler(src HealthSources) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		state := src.NATS()
		out := workerHealth{Status: "ok", Service: "marketflow-worker", NATS: state.String(),
			Consumers: src.Consumers(time.Now()), StartedAt: src.StartedAt}
		for _, j := range src.Jobs() {
			out.Jobs++
			if j.Restarts > 0 {
				out.Restarted = append(out.Restarted, j)
			}
		}
		code := http.StatusOK
		switch {
		case state == nats.CLOSED || len(out.Consumers.Stuck) > 0:
			out.Status, code = "unhealthy", http.StatusServiceUnavailable
		case state != nats.CONNECTED || len(out.Consumers.Down) > 0:
			out.Status = "degraded"
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(out)
	}
}
