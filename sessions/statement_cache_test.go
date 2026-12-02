package sessions

import (
	"context"
	"database/sql"
	"testing"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions/internal/stmtcache"
)

// kept reports how many statements db's connection has prepared to keep, and
// how many it keeps.
func kept(t *testing.T, db *sql.DB) (prepared, held int) {
	t.Helper()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.Raw(func(driver any) error {
		c := driver.(*stmtcache.Conn)
		prepared, held = c.Prepared(), c.Held()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return prepared, held
}

// The store opens its database on a statement-caching connection.
func TestStoreKeepsItsStatements(t *testing.T) {
	ctx := context.Background()
	store, _ := openTestStore(t, ModeDisk, nil, 0)
	session := acquireNamed(t, store, "kept")
	if err := session.AddMessage(ctx, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "one"}); err != nil {
		t.Fatal(err)
	}
	before, _ := kept(t, store.db)
	if before == 0 {
		t.Fatal("the store's connection has kept no statement")
	}
	for range 5 {
		if err := session.AddMessage(ctx, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "more"}); err != nil {
			t.Fatal(err)
		}
	}
	if after, _ := kept(t, store.db); after != before {
		t.Fatalf("five more of the same write prepared %d statements", after-before)
	}
}
