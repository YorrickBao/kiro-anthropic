package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFetchAccountIdentity(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/getUsageLimits", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer tok", r.Header.Get("Authorization"))
		writeJSON(w, http.StatusOK, map[string]any{
			"userInfo": map[string]any{"email": "user@example.com", "userId": "d-dir.uid"},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	target, _ := url.Parse(srv.URL)
	client := &http.Client{Transport: &rewriteTransport{host: target.Host, scheme: target.Scheme}}

	ident := fetchAccountIdentity(context.Background(), client, "us-east-1", "arn:x", "tok")
	assert.Equal(t, "user@example.com", ident.Email)
	assert.Equal(t, "d-dir.uid", ident.UserID)
}

func TestFetchAccountIdentityBestEffort(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	target, _ := url.Parse(srv.URL)
	client := &http.Client{Transport: &rewriteTransport{host: target.Host, scheme: target.Scheme}}

	// Failure returns a zero identity, not an error.
	assert.Equal(t, accountIdentity{}, fetchAccountIdentity(context.Background(), client, "us-east-1", "", "tok"))
}

func TestFindDuplicate(t *testing.T) {
	s, err := NewAccountStore(filepath.Join(t.TempDir(), "accounts.json"))
	require.NoError(t, err)
	require.NoError(t, s.Add(&StoredAccount{
		ID: "a", ClientID: "cid", RefreshToken: "ref",
		ProfileArn: "arn:1", Email: "u@x.com", CreatedAt: "1",
	}))

	// Same account, same profileArn, same email → duplicate.
	id, ok := s.FindDuplicate(StoredAccount{
		ClientID: "other", RefreshToken: "other",
		ProfileArn: "arn:1", Email: "u@x.com",
	})
	assert.True(t, ok)
	assert.Equal(t, "a", id)

	// Same profileArn but candidate has no email while stored does: could be a
	// different user in the same IdC profile → must NOT match.
	_, ok = s.FindDuplicate(StoredAccount{ClientID: "other", RefreshToken: "other", ProfileArn: "arn:1"})
	assert.False(t, ok,
		"same profileArn but candidate lacks email while stored has it: might be "+
			"a different user sharing the profile")

	// Match by email when profileArn differs/absent.
	id, ok = s.FindDuplicate(StoredAccount{Email: "u@x.com"})
	assert.True(t, ok)
	assert.Equal(t, "a", id)

	// Different account -> no match.
	_, ok = s.FindDuplicate(StoredAccount{ProfileArn: "arn:2", Email: "other@x.com"})
	assert.False(t, ok)

	// Candidate has NO identity but the stored account HAS identity. clientId
	// alone must NOT match here: two different AWS accounts signed in via the
	// same IdC start URL can share an OIDC client registration, so a bare
	// clientId match would wrongly merge distinct users. The refreshToken
	// rotates across re-imports, so it must NOT be part of the key either.
	_, ok = s.FindDuplicate(StoredAccount{ClientID: "cid", RefreshToken: "ref"})
	assert.False(t, ok,
		"candidate without identity must not match a stored account that HAS identity")
	_, ok = s.FindDuplicate(StoredAccount{ClientID: "cid", RefreshToken: "rotated-different"})
	assert.False(t, ok, "same clientId, rotated refreshToken -> still no match without identity")
	// Different clientId -> also no match.
	_, ok = s.FindDuplicate(StoredAccount{ClientID: "other-cid", RefreshToken: "ref"})
	assert.False(t, ok)
}

func TestFindDuplicateByClientIDWhenProfileArnEmpty(t *testing.T) {
	// Reproduces the bug: an import whose profileArn/email lookup failed (e.g.
	// --proxy none) stores neither, and its refreshToken rotates between
	// restarts. Dedup must still recognise it by clientId alone.
	s, err := NewAccountStore(filepath.Join(t.TempDir(), "accounts.json"))
	require.NoError(t, err)
	require.NoError(t, s.Add(&StoredAccount{
		ID: "first", ClientID: "C1", ClientSecret: "s", RefreshToken: "OLD",
		CreatedAt: "1",
	}))

	id, ok := s.FindDuplicate(StoredAccount{ClientID: "C1", ClientSecret: "s", RefreshToken: "NEW"})
	assert.True(t, ok, "same machine re-import must dedup despite rotated refreshToken")
	assert.Equal(t, "first", id)
}

// TestFindDuplicateProfileArnSameButEmailDifferent reproduces the cross-account
// overwrite bug in IdC (Enterprise) deployments: multiple users in the same AWS
// organization are assigned the same CodeWhisperer profile, so they share a
// profileArn even though they are different people. Dedup must NOT treat them
// as the same account — email is the user-level identity, and when both sides
// have email, a mismatch must override any profileArn match.
func TestFindDuplicateProfileArnSameButEmailDifferent(t *testing.T) {
	s, err := NewAccountStore(filepath.Join(t.TempDir(), "accounts.json"))
	require.NoError(t, err)
	require.NoError(t, s.Add(&StoredAccount{
		ID: "alice", ClientID: "cid-a", RefreshToken: "r-a",
		ProfileArn: "arn:aws:codewhisperer:us-east-1:111:profile/SHARED",
		Email:      "alice@example.com", CreatedAt: "1",
	}))

	// Bob: same profileArn (same org/profile), different email, different clientId.
	_, ok := s.FindDuplicate(StoredAccount{
		ClientID:     "cid-b",
		RefreshToken: "r-b",
		ProfileArn:   "arn:aws:codewhisperer:us-east-1:111:profile/SHARED",
		Email:        "bob@example.com",
	})
	assert.False(t, ok,
		"same profileArn but different email = different user, must NOT dedup")

	// Alice re-signs-in: same profileArn AND same email → duplicate.
	id, ok := s.FindDuplicate(StoredAccount{
		ClientID:     "cid-a-new",
		RefreshToken: "r-a-new",
		ProfileArn:   "arn:aws:codewhisperer:us-east-1:111:profile/SHARED",
		Email:        "alice@example.com",
	})
	assert.True(t, ok, "same profileArn AND same email = same user, must dedup")
	assert.Equal(t, "alice", id)
}

// TestFindDuplicateUserIDSurvivesEmailChange is the core reason userId is the
// primary key: an admin (or external IdP) changes the account's email. On the
// next sign-in the candidate carries the SAME userId but a DIFFERENT email.
// Dedup must recognise it as the same account (refresh in place) rather than
// leaving the old record as an orphan and inserting a new one.
func TestFindDuplicateUserIDSurvivesEmailChange(t *testing.T) {
	s, err := NewAccountStore(filepath.Join(t.TempDir(), "accounts.json"))
	require.NoError(t, err)
	require.NoError(t, s.Add(&StoredAccount{
		ID: "alice", ClientID: "cid-a", RefreshToken: "r-a",
		ProfileArn: "arn:shared", Email: "alice.old@example.com",
		UserID: "d-90660bbad1.alice-uuid", CreatedAt: "1",
	}))

	id, ok := s.FindDuplicate(StoredAccount{
		ClientID: "cid-a-new", RefreshToken: "r-a-new",
		ProfileArn: "arn:shared", Email: "alice.new@example.com",
		UserID: "d-90660bbad1.alice-uuid",
	})
	assert.True(t, ok, "same userId = same user even after an email change, must dedup")
	assert.Equal(t, "alice", id)
}

// TestFindDuplicateUserIDOverridesProfileArn verifies userId decides outright:
// two users in the same IdC org share a profileArn but have distinct userIds, so
// a userId mismatch must NOT be merged even though profileArn matches. Mirrors
// the real observation that share01 and yuyun.bao share profile/NVW3XE4VNPK9 but
// carry different userInfo.userId values.
func TestFindDuplicateUserIDOverridesProfileArn(t *testing.T) {
	s, err := NewAccountStore(filepath.Join(t.TempDir(), "accounts.json"))
	require.NoError(t, err)
	require.NoError(t, s.Add(&StoredAccount{
		ID: "share01", ClientID: "cid-1", RefreshToken: "r1",
		ProfileArn: "arn:aws:codewhisperer:us-east-1:495599739596:profile/NVW3XE4VNPK9",
		Email:      "usl.share01@bizops.com.cn", UserID: "d-90660bbad1.64484488",
		CreatedAt: "1",
	}))

	// Different person, same org/profileArn, different userId (and different email).
	_, ok := s.FindDuplicate(StoredAccount{
		ClientID: "cid-2", RefreshToken: "r2",
		ProfileArn: "arn:aws:codewhisperer:us-east-1:495599739596:profile/NVW3XE4VNPK9",
		Email:      "yuyun.bao@bizops.com.cn", UserID: "d-90660bbad1.848814b8",
	})
	assert.False(t, ok, "different userId = different user, must NOT dedup despite shared profileArn")
}

// TestFindDuplicateUserIDMissingFallsThroughToEmail covers backward
// compatibility: an older stored record predates the UserID field (email only),
// while the candidate now carries userId. The userId rule cannot decide (stored
// side empty), so it falls through to the email rule and still matches, letting
// ReplaceCredentials backfill the userId onto the old record.
func TestFindDuplicateUserIDMissingFallsThroughToEmail(t *testing.T) {
	s, err := NewAccountStore(filepath.Join(t.TempDir(), "accounts.json"))
	require.NoError(t, err)
	require.NoError(t, s.Add(&StoredAccount{
		ID: "legacy", ClientID: "cid", RefreshToken: "r",
		Email: "user@example.com", CreatedAt: "1",
		// No UserID — predates the field.
	}))

	id, ok := s.FindDuplicate(StoredAccount{
		ClientID: "cid-new", RefreshToken: "r-new",
		Email: "user@example.com", UserID: "d-dir.uid",
	})
	assert.True(t, ok, "candidate userId absent on stored side falls through to email match")
	assert.Equal(t, "legacy", id)
}

// TestFindDuplicateProfileArnFallbackWhenEmailMissing covers the case where one
// side has no email (e.g. an earlier import that could not resolve email). In
// that scenario profileArn is the only comparable identity, so a match is still
// correct — but only because email is genuinely unavailable, not ignored.
func TestFindDuplicateProfileArnFallbackWhenEmailMissing(t *testing.T) {
	s, err := NewAccountStore(filepath.Join(t.TempDir(), "accounts.json"))
	require.NoError(t, err)
	// Stored account has profileArn but no email.
	require.NoError(t, s.Add(&StoredAccount{
		ID: "no-email", ClientID: "cid", RefreshToken: "r",
		ProfileArn: "arn:shared", CreatedAt: "1",
	}))

	// Candidate has the same profileArn; email still empty. This is the same
	// account (e.g. re-import with network still failing for email) → match.
	id, ok := s.FindDuplicate(StoredAccount{
		ClientID: "cid2", RefreshToken: "r2", ProfileArn: "arn:shared",
	})
	assert.True(t, ok, "profileArn match when email is unavailable on both sides")
	assert.Equal(t, "no-email", id)
}

// TestFindDuplicateClientIDDoesNotOverrideIdentity reproduces the cross-account
// overwrite bug: two different AWS accounts signed in via the same IdC start URL
// can share the same OIDC clientId (AWS reuses the client registration for the
// same start URL). When the second account's profileArn/email lookup fails,
// path 3 (clientId fallback) must NOT match it against the first account — they
// are different accounts with different emails.
func TestFindDuplicateClientIDDoesNotOverrideIdentity(t *testing.T) {
	s, err := NewAccountStore(filepath.Join(t.TempDir(), "accounts.json"))
	require.NoError(t, err)
	// First account: fully resolved identity.
	require.NoError(t, s.Add(&StoredAccount{
		ID: "acct-a", ClientID: "shared-cid", RefreshToken: "r1",
		ProfileArn: "arn:account-a", Email: "alice@example.com", CreatedAt: "1",
	}))

	// Second account (different email, different profileArn) but same clientId
	// because the IdC start URL is the same. profileArn/email failed to resolve
	// (empty) on this candidate — path 3 would wrongly match acct-a.
	_, ok := s.FindDuplicate(StoredAccount{
		ClientID: "shared-cid", RefreshToken: "r2",
		// ProfileArn and Email both empty.
	})
	assert.False(t, ok,
		"different account with empty identity must not match by clientId alone "+
			"when the stored account HAS identity — it is a different person")
}

// TestFindDuplicateBackfillsExistingEmptyIdentity covers the scenario where an
// account was first stored with empty identity (profileArn/email lookup failed
// during import), and later the same account signs in via OAuth with a
// resolved profileArn. The candidate's clientId matches the stored account, and
// the candidate now carries the profileArn the stored one is missing. Dedup
// should match so the identity gets backfilled via ReplaceCredentials, rather
// than creating a duplicate.
func TestFindDuplicateBackfillsExistingEmptyIdentity(t *testing.T) {
	s, err := NewAccountStore(filepath.Join(t.TempDir(), "accounts.json"))
	require.NoError(t, err)
	// Stored account: identity empty, only clientId is set (imported with
	// network failure).
	require.NoError(t, s.Add(&StoredAccount{
		ID: "blank", ClientID: "C1", ClientSecret: "s", RefreshToken: "old",
		CreatedAt: "1",
	}))

	// Same account now arrives with profileArn resolved (via OAuth sign-in).
	id, ok := s.FindDuplicate(StoredAccount{
		ClientID: "C1", RefreshToken: "new",
		ProfileArn: "arn:now-resolved", Email: "user@example.com",
	})
	assert.True(t, ok, "candidate with identity + matching clientId should dedup "+
		"against a stored account whose identity is still empty")
	assert.Equal(t, "blank", id)
}

// TestFindDuplicateEmailBackfillsExistingEmptyIdentity is the email-only variant
// of the backfill scenario: stored account has empty identity, candidate arrives
// with only email (profileArn still empty) and matching clientId.
func TestFindDuplicateEmailBackfillsExistingEmptyIdentity(t *testing.T) {
	s, err := NewAccountStore(filepath.Join(t.TempDir(), "accounts.json"))
	require.NoError(t, err)
	require.NoError(t, s.Add(&StoredAccount{
		ID: "blank", ClientID: "C1", ClientSecret: "s", RefreshToken: "old",
		CreatedAt: "1",
	}))

	id, ok := s.FindDuplicate(StoredAccount{
		ClientID: "C1", RefreshToken: "new",
		Email: "user@example.com",
		// ProfileArn still empty.
	})
	assert.True(t, ok, "candidate with email + matching clientId should dedup "+
		"against a stored account whose identity is still empty")
	assert.Equal(t, "blank", id)
}

func TestReplaceCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.json")
	s, err := NewAccountStore(path)
	require.NoError(t, err)
	require.NoError(t, s.Add(&StoredAccount{
		ID: "a", Label: "keep me", ProfileArn: "arn:1",
		AccessToken: "old", RefreshToken: "oldref", CreatedAt: "1",
	}))

	err = s.ReplaceCredentials("a", &StoredAccount{
		AccessToken: "new", RefreshToken: "newref", ClientID: "c2", Email: "e@x.com", ProfileArn: "arn:1",
	})
	require.NoError(t, err)

	got, _ := s.Get("a")
	assert.Equal(t, "keep me", got.Label, "label preserved")
	assert.Equal(t, "1", got.CreatedAt, "createdAt preserved")
	assert.Equal(t, "new", got.AccessToken)
	assert.Equal(t, "newref", got.RefreshToken)
	assert.Equal(t, "e@x.com", got.Email)

	assert.Error(t, s.ReplaceCredentials("missing", &StoredAccount{}))
}
