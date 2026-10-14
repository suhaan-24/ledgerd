package ledger_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/suhaan-24/ledgerd/internal/ledger"
)

func TestEntriesPaginationIsStable(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user()
	a := e.account(u)
	for range 25 {
		e.fund(u, a, 1)
	}
	ctx := context.Background()

	seen := map[uuid.UUID]bool{}
	var order []ledger.Entry
	cursor := ""
	for page := 0; ; page++ {
		p, err := e.svc.ListEntries(ctx, u, a, 10, cursor)
		if err != nil {
			t.Fatal(err)
		}
		for _, en := range p.Entries {
			if seen[en.ID] {
				t.Fatalf("duplicate entry %s on page %d", en.ID, page)
			}
			seen[en.ID] = true
			order = append(order, en)
		}
		if page == 0 {
			// New money arrives between page requests. It is newer than the
			// cursor, so it must not shift or duplicate the older pages.
			for range 5 {
				e.fund(u, a, 1)
			}
		}
		if p.NextCursor == "" {
			break
		}
		cursor = p.NextCursor
	}
	if len(order) != 25 {
		t.Fatalf("paged %d entries, want the original 25 with no skips", len(order))
	}
	for i := 1; i < len(order); i++ {
		prev, cur := order[i-1], order[i]
		if cur.CreatedAt.After(prev.CreatedAt) {
			t.Fatalf("entries not newest-first at %d", i)
		}
	}
	// Running balances are consistent with the order.
	for i := 1; i < len(order); i++ {
		if order[i-1].BalanceAfter != order[i].BalanceAfter+order[i-1].Amount {
			t.Fatalf("balance_after chain broken at %d", i)
		}
	}
}

func TestEntriesCursorValidation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user()
	a, b := e.account(u), e.account(u)
	for range 3 {
		e.fund(u, a, 1)
		e.fund(u, b, 1)
	}
	ctx := context.Background()
	p, err := e.svc.ListEntries(ctx, u, a, 1, "")
	if err != nil || p.NextCursor == "" {
		t.Fatal(err)
	}
	if _, err := e.svc.ListEntries(ctx, u, b, 1, p.NextCursor); !errors.Is(err, ledger.ErrInvalidCursor) {
		t.Errorf("cursor reused on another account: %v", err)
	}
	if _, err := e.svc.ListEntries(ctx, u, a, 1, p.NextCursor+"x"); !errors.Is(err, ledger.ErrInvalidCursor) {
		t.Errorf("tampered cursor: %v", err)
	}
	for _, limit := range []int{0, -1, 101} {
		if _, err := e.svc.ListEntries(ctx, u, a, limit, ""); !errors.Is(err, ledger.ErrInvalidLimit) {
			t.Errorf("limit %d: %v", limit, err)
		}
	}
	empty := e.account(u)
	p, err = e.svc.ListEntries(ctx, u, empty, 10, "")
	if err != nil || len(p.Entries) != 0 || p.NextCursor != "" {
		t.Errorf("empty account: %+v %v", p, err)
	}
}
