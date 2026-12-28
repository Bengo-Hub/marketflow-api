package events

import (
	"time"

	"github.com/bengobox/marketflow-api/internal/config"
	"github.com/nats-io/nats.go"
	"go.uber.org/zap"
)

// Options are the connection options of every MarketFlow process. The connection never gives up on
// a NATS outage: the library's default is 60 tries, about two minutes, after which the process keeps
// running without its events until someone restarts it.
func Options(name string, logger *zap.Logger) []nats.Option {
	return []nats.Option{
		nats.Name(name),
		nats.Timeout(5 * time.Second),
		nats.ReconnectWait(2 * time.Second),
		nats.ReconnectJitter(500*time.Millisecond, 2*time.Second),
		nats.MaxReconnects(-1),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			logger.Warn("NATS disconnected, reconnecting", zap.Error(err))
		}),
		nats.ReconnectHandler(func(*nats.Conn) { logger.Info("NATS connected again") }),
		nats.ClosedHandler(func(nc *nats.Conn) { logger.Info("NATS connection closed", zap.Error(nc.LastError())) }),
	}
}

// Connect opens the API's NATS connection.
func Connect(cfg config.EventsConfig, logger *zap.Logger) (*nats.Conn, error) {
	return nats.Connect(cfg.NATSURL, Options("marketflow-api", logger)...)
}
