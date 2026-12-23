package devices

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/devices/events"
	"github.com/sipeed/picoclaw/pkg/logger"
	"github.com/sipeed/picoclaw/pkg/state"
)

const (
	radioPort = "/devices/pci/usb3/3-2"
	diskPort  = "/devices/pci/usb2/2-1"
)

type fakeSource struct{ ch chan *events.DeviceEvent }

func (f *fakeSource) Kind() events.Kind { return events.KindUSB }
func (f *fakeSource) Stop() error       { return nil }
func (f *fakeSource) Start(context.Context) (<-chan *events.DeviceEvent, error) {
	return f.ch, nil
}

type sentMessage struct {
	after time.Duration // since the test began
	text  string
}

// rig runs a Service against a fake USB source and records what reaches the bus.
type rig struct {
	source *fakeSource
	start  time.Time
	sent   []sentMessage
	devnum int
}

// runService calls play with fake time running, waits for the last summary and
// stops the service.
func runService(t *testing.T, play func(r *rig)) []sentMessage {
	t.Helper()
	sm := state.NewManager(t.TempDir())
	if err := sm.SetLastChannel("line:someone"); err != nil {
		t.Fatal(err)
	}
	var sent []sentMessage
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := &rig{source: &fakeSource{ch: make(chan *events.DeviceEvent)}, start: time.Now()}
		msgBus := bus.NewMessageBus()
		svc := NewService(Config{Enabled: true}, sm)
		svc.sources = append(svc.sources, r.source)
		svc.SetBus(msgBus)
		if err := svc.Start(ctx); err != nil {
			t.Fatal(err)
		}
		go func() {
			for {
				select {
				case m := <-msgBus.OutboundChan():
					r.sent = append(r.sent, sentMessage{time.Since(r.start), m.Content})
				case <-ctx.Done():
					return
				}
			}
		}()
		play(r)
		time.Sleep(7 * time.Hour) // longer than any wait, so that nothing is still held
		synctest.Wait()
		svc.Stop()
		synctest.Wait()
		sent = r.sent
	})
	return sent
}

// event gives every connection a new device number, as the kernel does.
func (r *rig) event(port string, action events.Action, product string) {
	r.devnum++
	r.source.ch <- &events.DeviceEvent{
		Action: action, Kind: events.KindUSB, Vendor: "Acme", Product: product,
		DeviceID: "3:" + strconv.Itoa(r.devnum),
		Raw:      map[string]string{"DEVPATH": port},
	}
}

func (r *rig) flap(port, product string, every, length time.Duration) (fed int) {
	for end := time.Now().Add(length); time.Now().Before(end); time.Sleep(every) {
		action := events.ActionRemove
		if fed%2 == 1 {
			action = events.ActionAdd
		}
		r.event(port, action, product)
		fed++
	}
	return fed
}

func assertTimes(t *testing.T, sent []sentMessage, want ...time.Duration) {
	t.Helper()
	got := make([]time.Duration, 0, len(sent))
	for _, m := range sent {
		got = append(got, m.after)
	}
	if len(got) != len(want) {
		t.Fatalf("messages at %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("messages at %v, want %v", got, want)
		}
	}
}

func assertContains(t *testing.T, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("message lacks %q:\n%s", w, text)
		}
	}
}

var heldBack = regexp.MustCompile(`Held back: (\d+)`)

// assertAccountsFor checks that the messages cover each of the fed events once.
func assertAccountsFor(t *testing.T, sent []sentMessage, fed int) {
	t.Helper()
	total := 0
	for _, m := range sent {
		counts := heldBack.FindAllStringSubmatch(m.text, -1)
		if len(counts) == 0 {
			total++
		}
		for _, c := range counts {
			n, _ := strconv.Atoi(c[1])
			total += n
		}
	}
	if total != fed {
		t.Errorf("messages account for %d events, fed %d", total, fed)
	}
}

func TestDeviceThatReconnectsAllDayCostsNineMessages(t *testing.T) {
	var fed int
	sent := runService(t, func(r *rig) {
		fed = r.flap(radioPort, "Radio", 5*time.Second, 24*time.Hour)
	})
	// The tenth has the last events of the day and goes out in the next one.
	if len(sent) != 10 || sent[0].after != 0 || sent[1].after != time.Minute || sent[9].after < 24*time.Hour {
		t.Errorf("%d messages, the first at %v and %v, the last at %v",
			len(sent), sent[0].after, sent[1].after, sent[len(sent)-1].after)
	}
	assertAccountsFor(t, sent, fed)
}

func TestMonthOfReconnectsOnEveryPortStaysUnderHalfOfTheQuota(t *testing.T) {
	fed := 0
	sent := runService(t, func(r *rig) {
		for range 30 * 24 * 12 {
			for _, port := range []string{"usb1/1-1", "usb2/2-1", "usb3/3-1", "usb4/4-1"} {
				r.event(port, events.ActionAdd, port)
				fed++
				time.Sleep(time.Second)
			}
			time.Sleep(5*time.Minute - 4*time.Second)
		}
	})
	if len(sent) > 150 {
		t.Errorf("%d messages in 30 days", len(sent))
	}
	assertAccountsFor(t, sent, fed)
}

func TestBurstsElsewhereDoNotSilenceAPortForLongerThanSixHours(t *testing.T) {
	var end time.Duration
	sent := runService(t, func(r *rig) {
		r.flap(radioPort, "Radio", time.Minute, 48*time.Hour)
		for i := range 4 {
			port := "usb1/1-" + strconv.Itoa(i)
			for range 60 {
				r.event(port, events.ActionAdd, "Other")
				r.event(radioPort, events.ActionAdd, "Radio")
				time.Sleep(time.Minute)
			}
		}
		r.flap(radioPort, "Radio", time.Minute, 48*time.Hour)
		end = time.Since(r.start)
	})
	var last time.Duration
	for _, m := range sent {
		if !strings.Contains(m.text, "Acme Radio") {
			continue
		}
		if gap := m.after - last; gap > 6*time.Hour+5*time.Minute {
			t.Errorf("no word about the radio between %v and %v", last, m.after)
		}
		last = m.after
	}
	if last < end {
		t.Errorf("no word about the radio after %v, its last event was at %v", last, end)
	}
}

func TestSummaryAccountsForEveryHeldEventAndEndsOnTheCurrentState(t *testing.T) {
	var start time.Time
	at := func(d time.Duration, layout string) string { return start.Add(d).Format(layout) }
	sent := runService(t, func(r *rig) {
		start = r.start
		r.event(radioPort, events.ActionRemove, "Radio")
		time.Sleep(10 * time.Second)
		r.event(radioPort, events.ActionAdd, "Bootloader")
		time.Sleep(10 * time.Second)
		r.event(radioPort, events.ActionRemove, "Bootloader")
		time.Sleep(10 * time.Second)
		r.event(radioPort, events.ActionAdd, "Radio")
		time.Sleep(time.Hour)
	})
	assertTimes(t, sent, 0, time.Minute)
	assertContains(t, sent[0].text, "Device Disconnected", "Acme Radio")
	if strings.Contains(sent[0].text, "Held back") {
		t.Errorf("first message talks about held events:\n%s", sent[0].text)
	}
	if !strings.HasPrefix(sent[1].text, "🔌 Device Connected\n\nType: usb\nDevice: Acme Radio\n") {
		t.Errorf("summary does not open with the current state:\n%s", sent[1].text)
	}
	assertContains(t, sent[1].text,
		"Held back: 3, from "+at(10*time.Second, "15:04:05")+" to "+at(30*time.Second, "15:04:05"),
		"Acme Bootloader: 1 connected, 1 disconnected",
		"Acme Radio: 1 connected, 0 disconnected",
		"the next message comes by ")
}

func TestAnotherPortIsNotDelayedByABurst(t *testing.T) {
	var unplugged time.Duration
	sent := runService(t, func(r *rig) {
		r.flap(radioPort, "Radio", 5*time.Second, 30*time.Minute)
		time.Sleep(time.Second)
		unplugged = time.Since(r.start)
		r.event(diskPort, events.ActionRemove, "Disk")
	})
	i := slices.IndexFunc(sent, func(m sentMessage) bool { return strings.Contains(m.text, "Acme Disk") })
	if i < 0 || sent[i].after != unplugged {
		t.Fatalf("disk unplugged at %v, messages: %v", unplugged, sent)
	}
	assertContains(t, sent[i].text, "Device Disconnected")
}

func TestEventsHoursApartGoOutAtOnce(t *testing.T) {
	sent := runService(t, func(r *rig) {
		for range 5 {
			r.event(diskPort, events.ActionRemove, "Disk")
			time.Sleep(time.Hour)
		}
	})
	assertTimes(t, sent, 0, 1*time.Hour, 2*time.Hour, 3*time.Hour, 4*time.Hour)
}

func TestCalmClearsABurst(t *testing.T) {
	var again time.Duration
	sent := runService(t, func(r *rig) {
		r.flap(radioPort, "Radio", 5*time.Second, 35*time.Minute)
		time.Sleep(32 * time.Hour)
		again = time.Since(r.start)
		r.event(radioPort, events.ActionRemove, "Radio")
		time.Sleep(10 * time.Second)
		r.event(radioPort, events.ActionAdd, "Radio")
		time.Sleep(time.Hour)
	})
	assertTimes(t, sent[len(sent)-2:], again, again+time.Minute)
}

func TestSummaryStillGoesOutWhenTheSourceDies(t *testing.T) {
	sent := runService(t, func(r *rig) {
		r.event(radioPort, events.ActionRemove, "Radio")
		r.event(radioPort, events.ActionAdd, "Radio")
		close(r.source.ch)
		time.Sleep(time.Hour)
	})
	assertTimes(t, sent, 0, time.Minute)
	assertContains(t, sent[1].text, "Held back: 1")
}

func TestStopWhileAnEventIsBeingSent(t *testing.T) {
	for range 200 {
		r := &rig{source: &fakeSource{ch: make(chan *events.DeviceEvent)}}
		svc := NewService(Config{Enabled: true}, state.NewManager(t.TempDir()))
		svc.sources = append(svc.sources, r.source)
		svc.SetBus(bus.NewMessageBus())
		if err := svc.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.event(radioPort, events.ActionRemove, "Radio")
		svc.Stop()
	}
}

func TestStopLogsHeldEventsAndSendsNothing(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "log")
	if err := logger.EnableFileLogging(logFile); err != nil {
		t.Fatal(err)
	}
	defer logger.DisableFileLogging()
	sm := state.NewManager(t.TempDir())
	if err := sm.SetLastChannel("line:someone"); err != nil {
		t.Fatal(err)
	}
	for round := 1; round <= 20; round++ {
		r := &rig{source: &fakeSource{ch: make(chan *events.DeviceEvent)}}
		msgBus := bus.NewMessageBus()
		svc := NewService(Config{Enabled: true}, sm)
		svc.sources = append(svc.sources, r.source)
		svc.SetBus(msgBus)
		if err := svc.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.event(radioPort, events.ActionRemove, "Radio")
		r.event(radioPort, events.ActionAdd, "Radio")
		svc.Stop()

		// The process may exit as soon as Stop returns, so the log must have it now.
		logged, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(string(logged), "Held back: 1"); n != round {
			t.Fatalf("%d of %d stops logged what they held", n, round)
		}
		if n := len(msgBus.OutboundChan()); n != 1 {
			t.Fatalf("%d messages on the bus, want only the first event", n)
		}
	}
}
