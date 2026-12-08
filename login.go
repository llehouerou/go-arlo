package arlo

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"uuid"
)

// renewBefore is how long before its expiry a token is replaced. Tokens last
// two hours.
const renewBefore = 10 * time.Minute

var (
	// errAuthRefused marks Arlo refusing /api/auth: bad credentials or the
	// rate limit. Retrying soon only prolongs the cooldown.
	errAuthRefused = errors.New("auth refused")
	// errNeedsCode marks a 2FA that cannot be done without Config.Code.
	errNeedsCode = errors.New("2FA needed but no code source configured")
)

// Login opens a Session once and saves it, then returns: to set it up ahead
// of Run, for instance through the first email two-factor. Never run it
// while a Client's Run uses the same SessionPath: each authentication
// rotates the trust cookie, and the loser's copy costs a new two-factor.
func Login(ctx context.Context, cfg Config) error {
	_, err := newAPI(cfg, defaultAuthHost, defaultAPIHost).login(ctx)
	return err
}

// streamAccess is what connecting to the Event stream takes once logged in.
type streamAccess struct {
	url, userID, token string
	expires            time.Time // the token's
}

// login opens the Session. It reuses the saved token while Arlo accepts it
// and it is not about to expire; otherwise it authenticates once, with
// two-factor by email until Arlo trusts this client as a browser. Arlo rate
// limits auth attempts with a long cooldown, so login never retries.
func (a *api) login(ctx context.Context) (streamAccess, error) {
	if err := a.load(); err != nil {
		return streamAccess{}, fmt.Errorf("arlo: read session: %w", err)
	}
	if a.sess.DeviceID == "" {
		a.sess.DeviceID = uuid.NewV4().String()
	}

	if expires := time.Unix(a.sess.Expires, 0); a.sess.Token != "" && time.Until(expires) > renewBefore {
		err := a.validate(ctx)
		switch {
		case err == nil:
			a.log.Info("arlo: saved token still valid", "expires", expires)
			return a.startSession(ctx)
		case !isRefusal(err):
			// An outage: authenticating now would spend a rate-limited
			// attempt, and the saved token may still be good after it.
			return streamAccess{}, fmt.Errorf("arlo: validate saved token: %w", err)
		}
		a.log.Info("arlo: saved token refused, authenticating", "err", err)
	}

	if err := a.authenticate(ctx); err != nil {
		return streamAccess{}, fmt.Errorf("arlo: %w", err)
	}
	return a.startSession(ctx)
}

// authData is the token part of /api/auth, startAuth and finishAuth answers.
// The last two nest it under accessToken.
type authData struct {
	Token           string    `json:"token"`
	UserID          string    `json:"userId"`
	ExpiresIn       int64     `json:"expiresIn"` // a Unix time, despite the name
	AuthCompleted   bool      `json:"authCompleted"`
	BrowserAuthCode string    `json:"browserAuthCode"`
	AccessToken     *authData `json:"accessToken"`
}

func (a *api) setAuth(data json.RawMessage) (authData, error) {
	var d authData
	if err := json.Unmarshal(data, &d); err != nil {
		return d, err
	}
	t := d
	if d.AccessToken != nil {
		t = *d.AccessToken
	}
	if t.Token == "" || t.UserID == "" {
		return d, errors.New("no token in auth answer")
	}
	a.sess.Token, a.sess.UserID, a.sess.Expires = t.Token, t.UserID, t.ExpiresIn
	if bac := cmp.Or(t.BrowserAuthCode, d.BrowserAuthCode); bac != "" {
		a.sess.BrowserAuthCode = bac
	}
	return d, nil
}

// authenticate logs in: credentials to /api/auth, a second factor when Arlo
// leaves the auth incomplete, a check of the new token, and, when the second
// factor went by email, the pairing that lets later logins skip it.
func (a *api) authenticate(ctx context.Context) error {
	a.preflight(ctx, "/api/auth")
	data, err := a.authCall(ctx, http.MethodPost, "/api/auth", false, map[string]any{
		"email":     a.email,
		"password":  base64.StdEncoding.EncodeToString([]byte(a.password)),
		"language":  "en",
		"EnvSource": "prod",
	})
	if isRefusal(err) {
		return fmt.Errorf("%w: %w", errAuthRefused, err)
	}
	if err != nil {
		return err
	}
	auth, err := a.setAuth(data)
	if err != nil {
		return fmt.Errorf("/api/auth: %w", err)
	}

	paired := false
	if !auth.AuthCompleted {
		if paired, err = a.secondFactor(ctx); err != nil {
			return err
		}
	}

	// Save at once: startAuth on a trusted browser rotates the
	// browser_trust cookie and voids the old one, so losing the new one
	// costs an email 2FA. The token alone also spares the next auth.
	if err := a.save(); err != nil {
		return fmt.Errorf("write session: %w", err)
	}
	if err := a.validate(ctx); err != nil {
		return err
	}
	if !paired || a.sess.BrowserAuthCode == "" {
		return nil
	}
	if _, err := a.authCall(ctx, http.MethodPost, "/api/startPairingFactor", true, map[string]any{
		"factorAuthCode": a.sess.BrowserAuthCode,
		"factorData":     "",
		"factorType":     "BROWSER",
	}); err != nil {
		return fmt.Errorf("pair browser: %w", err)
	}
	a.log.Info("arlo: browser paired, next logins skip 2FA")
	if err := a.save(); err != nil {
		return fmt.Errorf("write session: %w", err)
	}
	return nil
}

// isRefusal reports whether err is Arlo turning a request down. A 5xx, from
// Arlo or from Cloudflare in front of it, is an outage instead: transient.
func isRefusal(err error) bool {
	var e *apiError
	return errors.As(err, &e) && e.status < http.StatusInternalServerError
}

// errUntrusted is getFactorId's error for a browser Arlo does not trust.
const errUntrusted = 9261

// secondFactor completes an auth Arlo left incomplete. A trusted browser
// needs no code; otherwise the code is emailed and the browser gets paired
// afterwards, which it reports. Only an explicit "not trusted" leads to the
// email: any other refusal of the trust check, as during an outage of Arlo's
// identity service, fails the auth so that a later retry finds the trust
// cookie still good.
func (a *api) secondFactor(ctx context.Context) (paired bool, err error) {
	a.preflight(ctx, "/api/getFactorId")
	data, err := a.authCall(ctx, http.MethodPost, "/api/getFactorId", true, map[string]any{
		"factorType": "BROWSER",
		"factorData": "",
		"userId":     a.sess.UserID,
	})
	var refused *apiError
	if err != nil && (!errors.As(err, &refused) || refused.arloErr != errUntrusted) {
		return false, fmt.Errorf("trusted browser check: %w", err)
	}
	if err != nil {
		a.log.Warn("arlo: browser not trusted, 2FA by email", "err", err)
	}
	if err == nil {
		var f struct {
			FactorID string `json:"factorId"`
		}
		if err := json.Unmarshal(data, &f); err != nil {
			return false, fmt.Errorf("/api/getFactorId: %w", err)
		}
		a.log.Info("arlo: trusted browser, no 2FA")
		a.preflight(ctx, "/api/startAuth")
		data, err := a.authCall(ctx, http.MethodPost, "/api/startAuth", true, map[string]any{
			"factorId":   f.FactorID,
			"factorType": "BROWSER",
			"userId":     a.sess.UserID,
		})
		if err != nil {
			return false, err
		}
		_, err = a.setAuth(data)
		return false, err
	}

	if a.code == nil {
		return false, errNeedsCode
	}
	data, err = a.authCall(ctx, http.MethodGet,
		"/api/getFactors?data="+strconv.FormatInt(time.Now().Unix(), 10), true, nil)
	if err != nil {
		return false, err
	}
	var factors struct {
		Items []struct {
			FactorID   string `json:"factorId"`
			FactorType string `json:"factorType"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &factors); err != nil {
		return false, fmt.Errorf("/api/getFactors: %w", err)
	}
	factorID := ""
	for _, f := range factors.Items {
		if strings.EqualFold(f.FactorType, "EMAIL") {
			factorID = f.FactorID
			break
		}
	}
	if factorID == "" {
		return false, errors.New("2FA needed but the account has no email factor")
	}

	a.log.Info("arlo: 2FA by email")
	since := time.Now()
	a.preflight(ctx, "/api/startAuth")
	// factorType stays BROWSER, with the email factor's id.
	data, err = a.authCall(ctx, http.MethodPost, "/api/startAuth", true, map[string]any{
		"factorId":   factorID,
		"factorType": "BROWSER",
		"userId":     a.sess.UserID,
	})
	if err != nil {
		return false, err
	}
	var start struct {
		FactorAuthCode string `json:"factorAuthCode"`
	}
	if err := json.Unmarshal(data, &start); err != nil || start.FactorAuthCode == "" {
		return false, errors.New("/api/startAuth: no factorAuthCode")
	}
	code, err := a.code(ctx, since)
	if err != nil {
		return false, fmt.Errorf("2FA code: %w", err)
	}
	data, err = a.authCall(ctx, http.MethodPost, "/api/finishAuth", true, map[string]any{
		"factorAuthCode":   start.FactorAuthCode,
		"otp":              code,
		"isBrowserTrusted": true,
	})
	if err != nil {
		return false, err
	}
	_, err = a.setAuth(data)
	return true, err
}

func (a *api) validate(ctx context.Context) error {
	_, err := a.authCall(ctx, http.MethodGet,
		"/api/validateAccessToken?data="+strconv.FormatInt(time.Now().Unix(), 10), true, nil)
	return err
}

// startSession fetches the session details the event stream needs.
func (a *api) startSession(ctx context.Context) (streamAccess, error) {
	data, err := a.apiCall(ctx, http.MethodGet, "/hmsweb/users/session/v3", nil, nil)
	if err != nil {
		return streamAccess{}, fmt.Errorf("arlo: start session: %w", err)
	}
	var s struct {
		MQTTURL string `json:"mqttUrl"`
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return streamAccess{}, fmt.Errorf("arlo: start session: %w", err)
	}
	a.log.Info("arlo: session started", "mqttUrl", s.MQTTURL)
	return streamAccess{url: s.MQTTURL, userID: a.sess.UserID, token: a.sess.Token, expires: time.Unix(a.sess.Expires, 0)}, nil
}
