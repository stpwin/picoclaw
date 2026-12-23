package devices

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/constants"
	"github.com/sipeed/picoclaw/pkg/devices/events"
	"github.com/sipeed/picoclaw/pkg/devices/sources"
	"github.com/sipeed/picoclaw/pkg/logger"
	"github.com/sipeed/picoclaw/pkg/state"
)

type Service struct {
	bus     *bus.MessageBus
	state   *state.Manager
	sources []events.EventSource
	enabled bool
	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.RWMutex
	wg      sync.WaitGroup // one per handleEvents
}

type Config struct {
	Enabled    bool
	MonitorUSB bool // When true, monitor USB hotplug (Linux only)
	// Future: MonitorBluetooth, MonitorPCI, etc.
}

func NewService(cfg Config, stateMgr *state.Manager) *Service {
	s := &Service{
		state:   stateMgr,
		enabled: cfg.Enabled,
		sources: make([]EventSource, 0),
	}

	if cfg.Enabled && cfg.MonitorUSB {
		s.sources = append(s.sources, sources.NewUSBMonitor())
	}

	return s
}

func (s *Service) SetBus(msgBus *bus.MessageBus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bus = msgBus
}

func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.enabled || len(s.sources) == 0 {
		logger.InfoC("devices", "Device event service disabled or no sources")
		return nil
	}

	s.ctx, s.cancel = context.WithCancel(ctx)
	runCtx := s.ctx

	for _, src := range s.sources {
		eventCh, err := src.Start(s.ctx)
		if err != nil {
			logger.ErrorCF("devices", "Failed to start source", map[string]any{
				"kind":  src.Kind(),
				"error": err.Error(),
			})
			continue
		}
		s.wg.Go(func() { s.handleEvents(runCtx, src.Kind(), eventCh) })
		logger.InfoCF("devices", "Device source started", map[string]any{
			"kind": src.Kind(),
		})
	}

	logger.InfoC("devices", "Device event service started")
	return nil
}

func (s *Service) Stop() {
	s.mu.Lock()
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}

	for _, src := range s.sources {
		src.Stop()
	}
	s.mu.Unlock()

	s.wg.Wait() // without mu, which sendNotification needs to finish

	logger.InfoC("devices", "Device event service stopped")
}

func (s *Service) handleEvents(ctx context.Context, kind events.Kind, eventCh <-chan *events.DeviceEvent) {
	hold := holdback{}
	for {
		var due <-chan time.Time
		if at, ok := hold.nextDue(); ok {
			due = time.After(time.Until(at))
		} else if eventCh == nil {
			return
		}

		select {
		case ev, ok := <-eventCh:
			if !ok {
				eventCh = nil // the source died, but what it reported still goes out
				continue
			}
			if ev == nil {
				continue
			}
			sendNow := hold.admit(ev, time.Now())
			logger.InfoCF("devices", "Device event", map[string]any{
				"kind":   ev.Kind,
				"action": ev.Action,
				"device": deviceName(ev),
				"held":   !sendNow,
			})
			if sendNow {
				s.sendNotification(ev.FormatMessage())
			}
		case <-due:
			if summary := hold.takeDue(time.Now()); summary != "" {
				s.sendNotification(summary)
			}
		case <-ctx.Done():
			// Only the log gets these. A shutdown closes the channels before it
			// stops this service, so there is nothing left to send them on.
			if summary := hold.takeAll(time.Now()); summary != "" {
				logger.WarnCF("devices", "Stopping with device events held back", map[string]any{
					"kind":    kind,
					"summary": summary,
				})
			}
			return
		}
	}
}

func (s *Service) sendNotification(msg string) {
	s.mu.RLock()
	msgBus := s.bus
	s.mu.RUnlock()

	if msgBus == nil {
		return
	}

	lastChannel := s.state.GetLastChannel()
	if lastChannel == "" {
		logger.DebugCF("devices", "No last channel, skipping notification", map[string]any{
			"event": msg,
		})
		return
	}

	platform, userID := parseLastChannel(lastChannel)
	if platform == "" || userID == "" || constants.IsInternalChannel(platform) {
		return
	}

	pubCtx, pubCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer pubCancel()
	if err := msgBus.PublishOutbound(pubCtx, bus.OutboundMessage{
		Context: bus.NewOutboundContext(platform, userID, ""),
		Content: msg,
	}); err != nil {
		logger.WarnCF("devices", "Device notification not sent", map[string]any{
			"error":   err.Error(),
			"message": msg,
		})
		return
	}

	logger.InfoCF("devices", "Device notification sent", map[string]any{
		"to": platform,
	})
}

func parseLastChannel(lastChannel string) (platform, userID string) {
	if lastChannel == "" {
		return "", ""
	}
	parts := strings.SplitN(lastChannel, ":", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", ""
	}
	return parts[0], parts[1]
}
