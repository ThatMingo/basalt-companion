package confirm

import (
	"testing"
	"time"
)

func TestConfirmLifecycleAndSessionBinding(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	st := NewStore()
	st.now = func() time.Time { return now }

	called := 0
	p := st.Plan("sess-a", Preview{Title: "Delete pack", Paths: []string{"/tmp/a.basalt"}}, func() (any, error) {
		called++
		return "ok", nil
	})
	if p.Token == "" {
		t.Fatal("expected non-empty token")
	}

	// Wrong session must fail and not consume token
	if _, _, err := st.Execute("sess-b", p.Token); err == nil {
		t.Fatal("expected wrong session to fail")
	}

	// Matching session executes once
	title, res, err := st.Execute("sess-a", p.Token)
	if err != nil || title != "Delete pack" || res != "ok" || called != 1 {
		t.Fatalf("unexpected execute result: title=%q res=%v err=%v called=%d", title, res, err, called)
	}

	// Replay must fail
	if _, _, err := st.Execute("sess-a", p.Token); err == nil {
		t.Fatal("expected token replay to fail")
	}

	// Expiry check
	p2 := st.Plan("sess-a", Preview{Title: "Expiring"}, func() (any, error) { return nil, nil })
	now = now.Add(DefaultTTL + time.Second)
	if _, _, err := st.Execute("sess-a", p2.Token); err == nil {
		t.Fatal("expected expired token to fail")
	}
}
