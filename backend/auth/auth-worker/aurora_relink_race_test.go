package main

import (
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestRelinkConcurrent：同じ証明で同時に 2 本入っても、どちらも同じアカウントで入る（片方が先に付け替えても 409 にしない）。
// 前は 2 本が本当に重なると必ず片方が 409 になり、TestRelink の「同時に 2 本」がまれに落ちていた。
func TestRelinkConcurrent(t *testing.T) {
	ctx := testDB(t)
	a, c := newTestServer(t, 'a'), newTestServer(t, 'c')
	a.node, c.node = randomNodeID(t), randomNodeID(t)
	profile := &fakeProfile{names: map[string]string{}}
	psrv := httptest.NewServer(profile)
	defer psrv.Close()
	oldProfile, oldKey := profileServiceURL, internalAPIKey
	profileServiceURL, internalAPIKey = psrv.URL, "test-internal-key"
	defer func() { profileServiceURL, internalAPIKey = oldProfile, oldKey }()
	core := newFakeCore(randomNodeID(t))
	srv := httptest.NewServer(core)
	defer srv.Close()
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), coreURL: srv.URL, maxAccts: 1 << 30, newDay: 1 << 30}
	resetPeersCache()
	for _, s := range []testServer{a, c} {
		if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_peer_keys (node_id, kid, pub) VALUES ($1, $2, $3)`, s.node, s.kid(), []byte(s.pub)); err != nil {
			t.Fatal(err)
		}
	}
	v := bReq{Home: c.node, HomeName: "鯖C"}
	eff := time.Now().Add(-time.Hour).Unix()
	fails := 0
	for n := 0; n < 20; n++ {
		f5 := newAuroraAccount(t, ctx, a.node, "ななこ@鯖A")
		y5 := uuid.NewString()
		as5 := auroraAssertion{Iss: c.node, Sub: y5, Gid: uuid.NewString(), Name: "ななこ"}
		ch5 := checkMoveChain(ctx, c.node, as5, []string{certFor(t, a, f5.homeUser.String(), c, y5, eff)})
		var wg sync.WaitGroup
		errs := make([]error, 2)
		ids := make([]uuid.UUID, 2)
		for i := range errs {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				var u sessionUser
				u, errs[i] = findOrCreateAuroraAccount(ctx, v, as5, ch5)
				ids[i] = u.ID
			}(i)
		}
		wg.Wait()
		for i, e := range errs {
			if e != nil || ids[i] != f5.userID {
				fails++
				if fails == 1 {
					t.Logf("first failure: %v %v", ids[i], e)
				}
			}
		}
		if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_relinks WHERE user_id = $1", f5.userID); n != 1 {
			t.Fatalf("relinks: %d", n)
		}
	}
	if fails > 0 {
		t.Fatalf("concurrent logins with one certificate failed: %d / 40", fails)
	}
}
