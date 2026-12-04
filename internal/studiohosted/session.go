// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package studiohosted

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/url"
	"sync"
	"time"
)

// ErrSessionEnded means the person's session is over: it expired, was logged out,
// or the provider or cluster stopped accepting the person's token. Nothing else is
// tried in its place.
var ErrSessionEnded = errors.New("studio session ended")

// Session is one signed-in person. It holds the tokens the provider issued and
// nothing the browser can see.
type Session struct {
	manager  *Manager
	key      string
	subject  string
	username string
	csrf     string
	created  time.Time

	mu           sync.Mutex
	lastSeen     time.Time
	ended        bool
	idToken      string
	idExpiry     time.Time
	accessToken  string
	accessExpiry time.Time
	refreshToken string
	bearer       string
	bearerExpiry time.Time
}

type sessionKey struct{}

// SessionFrom returns the session a request was authenticated with. The middleware
// sets it; a request without one has no person to act as.
func SessionFrom(ctx context.Context) (*Session, bool) {
	s, ok := ctx.Value(sessionKey{}).(*Session)
	return s, ok && s != nil
}

// Username is the name shown for the person. It does not decide what they may do.
func (s *Session) Username() string { return s.username }

// CSRFToken is the value a state-changing request must send in the CSRF header.
func (s *Session) CSRFToken() string { return s.csrf }

func (s *Session) csrfMatches(candidate string) bool {
	return subtle.ConstantTimeCompare([]byte(s.csrf), []byte(candidate)) == 1
}

// End closes the session. Its tokens are dropped and its cookie stops working.
func (s *Session) End() {
	s.mu.Lock()
	s.endLocked()
	s.mu.Unlock()
	s.manager.forget(s.key)
}

func (s *Session) endLocked() {
	s.ended = true
	s.idToken, s.accessToken, s.refreshToken, s.bearer = "", "", "", ""
}

// aliveLocked reports whether the session may still be used at now.
func (s *Session) aliveLocked(now time.Time) bool {
	m := s.manager.cfg
	return !s.ended && now.Before(s.created.Add(m.MaxSession)) && now.Before(s.lastSeen.Add(m.IdleTimeout))
}

// touch reports whether the session is still usable and, when the request is the
// person's own activity, records it.
func (s *Session) touch(now time.Time, activity bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.aliveLocked(now) {
		s.endLocked()
		return false
	}
	if activity {
		s.lastSeen = now
	}
	return true
}

// Credential returns the token to call the cluster with, renewing it first when it
// is about to expire. When the provider will not renew it, the session ends.
func (s *Session) Credential(ctx context.Context) (Credential, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.manager.cfg.Now()
	if !s.aliveLocked(now) {
		s.endLocked()
		s.manager.forget(s.key)
		return Credential{}, ErrSessionEnded
	}
	if s.bearer != "" && now.Add(refreshSkew).Before(s.bearerExpiry) {
		return Credential{token: s.bearer}, nil
	}
	if err := s.renewLocked(ctx, now); err != nil {
		s.manager.cfg.Logger.Info("studio session ended", "reason", err.Error())
		s.endLocked()
		s.manager.forget(s.key)
		return Credential{}, ErrSessionEnded
	}
	return Credential{token: s.bearer}, nil
}

var (
	errNoRefresh      = errors.New("token expired and the provider issued no refresh token")
	errRefreshFailed  = errors.New("the provider refused to renew the token")
	errRefreshSubject = errors.New("the renewed token is for a different person")
	errNoIDToken      = errors.New("the provider's renewal carried no ID token")
	errExchangeFailed = errors.New("the provider refused the token exchange")
)

// renewLocked gets a fresh bearer. A token that is near its end but still valid is
// kept when the provider issued no refresh token; one that has ended is not.
func (s *Session) renewLocked(ctx context.Context, now time.Time) error {
	m := s.manager

	if s.subjectNeedsRefreshLocked(now) {
		switch {
		case s.refreshToken != "":
			if err := s.refreshLocked(ctx, now); err != nil {
				return err
			}
		case s.subjectEndedLocked(now):
			return errNoRefresh
		}
	}
	switch m.cfg.TokenSource {
	case SourceIDToken:
		s.bearer, s.bearerExpiry = s.idToken, s.idExpiry
	case SourceAccessToken:
		s.bearer, s.bearerExpiry = s.accessToken, s.accessExpiry
	case SourceExchange:
		subject, subjectType := s.accessToken, tokenTypeAccess
		if m.cfg.ExchangeSubjectToken == SourceIDToken {
			subject, subjectType = s.idToken, tokenTypeID
		}
		token, expiry, err := m.exchange(ctx, subject, subjectType, now)
		if err != nil {
			return errExchangeFailed
		}
		s.bearer, s.bearerExpiry = token, expiry
	}
	if s.bearer == "" || !now.Before(s.bearerExpiry) {
		return errRefreshFailed
	}
	return nil
}

// subjectEndedLocked reports whether the token the bearer comes from has expired.
func (s *Session) subjectEndedLocked(now time.Time) bool {
	m := s.manager.cfg
	idEnds := m.TokenSource == SourceIDToken || (m.TokenSource == SourceExchange && m.ExchangeSubjectToken == SourceIDToken)
	if idEnds {
		return !now.Before(s.idExpiry)
	}
	return !now.Before(s.accessExpiry)
}

// subjectNeedsRefreshLocked reports whether the provider-issued token the bearer is
// taken from is near its end. With exchange, the exchanged token is renewed from the
// subject token, which is refreshed only when it is itself near its end.
func (s *Session) subjectNeedsRefreshLocked(now time.Time) bool {
	m := s.manager.cfg
	switch m.TokenSource {
	case SourceIDToken:
		return !now.Add(refreshSkew).Before(s.idExpiry)
	case SourceAccessToken:
		return !now.Add(refreshSkew).Before(s.accessExpiry)
	default:
		if m.ExchangeSubjectToken == SourceIDToken {
			return !now.Add(refreshSkew).Before(s.idExpiry)
		}
		return !now.Add(refreshSkew).Before(s.accessExpiry)
	}
}

// refreshLocked trades the refresh token for new tokens. The new ID token must name
// the same subject, so a session cannot be taken over by whoever the provider now
// associates with the refresh token.
func (s *Session) refreshLocked(ctx context.Context, now time.Time) error {
	m := s.manager
	resp, err := m.tokenRequest(ctx, m.tokenURL, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {s.refreshToken}})
	if err != nil || resp.AccessToken == "" || resp.ExpiresIn <= 0 {
		return errRefreshFailed
	}
	if resp.IDToken == "" {
		return errNoIDToken
	}
	verified, err := m.verifier.Verify(m.providerContext(ctx), resp.IDToken)
	if err != nil {
		return errRefreshFailed
	}
	if verified.Subject != s.subject {
		return errRefreshSubject
	}
	s.idToken, s.idExpiry = resp.IDToken, verified.Expiry
	s.accessToken, s.accessExpiry = resp.AccessToken, now.Add(time.Duration(resp.ExpiresIn)*time.Second)
	if resp.RefreshToken != "" {
		s.refreshToken = resp.RefreshToken
	}
	return nil
}
