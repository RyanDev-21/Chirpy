package ws

import (
	"strings"
	"testing"
	"time"

	"RyanDev-21.com/Chirpy/internal/platform/reqctx"
	"github.com/google/uuid"
)

func TestTickets(t *testing.T) {
	tk := NewTickets("secret")
	now := time.Now()
	tk.now = func() time.Time { return now }
	u := uuid.New()
	ticket, err := tk.Issue(u)
	if err != nil || strings.ContainsAny(ticket, "+/=") {
		t.Fatalf("ticket %q must be URL-safe: %v", ticket, err)
	}
	if got, issued, ok := tk.Redeem(ticket); !ok || got != u || !issued.Equal(now.Truncate(time.Millisecond)) {
		t.Fatalf("redeem = %v %v %v", got, issued, ok)
	}
	if _, _, ok := tk.Redeem(ticket); ok {
		t.Fatal("a ticket works only once")
	}
	late, _ := tk.Issue(u)
	now = now.Add(TicketTTL)
	if _, _, ok := tk.Redeem(late); ok {
		t.Fatal("expired ticket accepted")
	}
	// another server secret, a changed user, garbage
	other, _ := NewTickets("other").Issue(u)
	fresh, _ := tk.Issue(u)
	raw := []byte(fresh)
	raw[3] ^= 1
	for _, bad := range []string{other, string(raw), "", "abc", strings.Repeat("A", 200)} {
		if _, _, ok := tk.Redeem(bad); ok {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestTicketCarriesDevice(t *testing.T) {
	tk := NewTickets("secret")
	u, d := uuid.New(), reqctx.Device{ID: uuid.New(), Web: true}
	ticket, err := tk.IssueFor(u, d)
	if err != nil {
		t.Fatal(err)
	}
	if got, dev, _, ok := tk.RedeemDevice(ticket); !ok || got != u || dev != d {
		t.Fatalf("redeem = %v %v %v", got, dev, ok)
	}
	plain, _ := tk.Issue(u)
	if _, dev, _, ok := tk.RedeemDevice(plain); !ok || dev.ID != uuid.Nil || dev.Web {
		t.Fatalf("no device: %v %v", dev, ok)
	}
}
