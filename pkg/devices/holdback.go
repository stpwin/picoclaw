package devices

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/sipeed/picoclaw/pkg/devices/events"
)

// A push can cost money: LINE allows 300 a month on its free plan. So the first
// event on a port goes out at once, and later ones wait for one summary. Every
// message about a port raises its level by one, and the wait after it is
// firstWait * waitGrowth^(level-1). The level drops by one every levelDecay.
//
// A device that never stops reconnecting then costs 9 messages on the first day
// and about 4 a day after that.
const (
	firstWait  = time.Minute
	waitGrowth = 4
	levelDecay = 6 * time.Hour
	maxLevel   = 5.25 // a wait of 6 hours
)

// holdback decides when events may be sent. It keeps one record per port, so a
// device that keeps reconnecting cannot delay news about another one.
type holdback map[string]*port

type port struct {
	level  float64 // as of sentAt
	sentAt time.Time
	until  time.Time // no message about this port before then
	held   heldEvents
}

type heldEvents struct {
	total       int
	first, last time.Time
	latest      *events.DeviceEvent
	devices     []heldDevice // in order of first appearance
}

type heldDevice struct {
	name           string
	added, removed int
}

// admit reports whether ev may be sent now. If not, ev waits for takeDue.
func (h holdback) admit(ev *events.DeviceEvent, now time.Time) bool {
	key := portKey(ev)
	p := h[key]
	if p == nil {
		p = &port{}
		h[key] = p
	}
	if p.held.total == 0 && !now.Before(p.until) {
		p.sent(now)
		return true
	}
	p.held.add(ev, now)
	return false
}

// nextDue returns when the earliest summary may go out.
func (h holdback) nextDue() (time.Time, bool) {
	var due time.Time
	for _, p := range h {
		if p.held.total > 0 && (due.IsZero() || p.until.Before(due)) {
			due = p.until
		}
	}
	return due, !due.IsZero()
}

// takeDue returns one summary of everything held, or "" if no port's wait is
// over. Ports that still have to wait join in, because one message costs the
// same however many ports it covers.
func (h holdback) takeDue(now time.Time) string {
	if due, ok := h.nextDue(); !ok || now.Before(due) {
		return ""
	}
	return h.takeAll(now)
}

// takeAll returns one summary of everything held, or "" if nothing is.
func (h holdback) takeAll(now time.Time) string {
	var waiting []*port
	for _, p := range h {
		if p.held.total > 0 {
			waiting = append(waiting, p)
		}
	}
	slices.SortFunc(waiting, func(a, b *port) int { return a.held.first.Compare(b.held.first) })

	parts := make([]string, 0, len(waiting))
	for _, p := range waiting {
		p.sent(now)
		parts = append(parts, fmt.Sprintf("%s\nIf this goes on, the next message comes by %s.\n",
			p.held.summary(), p.until.Format("15:04:05")))
		p.held = heldEvents{}
	}
	return strings.Join(parts, "\n")
}

func (p *port) sent(now time.Time) {
	calmed := float64(now.Sub(p.sentAt)) / float64(levelDecay)
	p.level = min(max(p.level-calmed, 0)+1, maxLevel)
	p.sentAt = now
	p.until = now.Add(time.Duration(float64(firstWait) * math.Pow(waitGrowth, p.level-1)))
}

func (h *heldEvents) add(ev *events.DeviceEvent, now time.Time) {
	if h.total == 0 {
		h.first = now
	}
	h.total++
	h.last = now
	h.latest = ev

	name := deviceName(ev)
	i := slices.IndexFunc(h.devices, func(d heldDevice) bool { return d.name == name })
	if i < 0 {
		i = len(h.devices)
		h.devices = append(h.devices, heldDevice{name: name})
	}
	if ev.Action == events.ActionRemove {
		h.devices[i].removed++
	} else {
		h.devices[i].added++
	}
}

// summary leads with the latest event, because that is the state the port is in now.
func (h *heldEvents) summary() string {
	var b strings.Builder
	b.WriteString(h.latest.FormatMessage())
	fmt.Fprintf(&b, "\nHeld back: %d, from %s to %s\n",
		h.total, h.first.Format("15:04:05"), h.last.Format("15:04:05"))
	for _, d := range h.devices {
		fmt.Fprintf(&b, "%s: %d connected, %d disconnected\n", d.name, d.added, d.removed)
	}
	return b.String()
}

func deviceName(ev *events.DeviceEvent) string {
	return ev.Vendor + " " + ev.Product
}

// portKey names the place a device is plugged into. DeviceID cannot: it holds
// the USB device number, and the kernel assigns a new one at every reconnect.
func portKey(ev *events.DeviceEvent) string {
	if path := ev.Raw["DEVPATH"]; path != "" {
		return path
	}
	return deviceName(ev) + " " + ev.Serial
}
