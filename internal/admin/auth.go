package admin

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"qoder2api/internal/config"
)

const (
	sessionCookieName = "admin_session"
	sessionDuration   = 24 * time.Hour

	loginMaxBackoff = 30 * time.Second
	loginPruneAge   = time.Hour
)

func generateSessionToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func (a *Admin) createSession() (string, error) {
	token, err := generateSessionToken()
	if err != nil {
		return "", err
	}
	now := a.now()
	a.sessionMu.Lock()
	a.sessions[token] = now.Add(sessionDuration)
	for k, exp := range a.sessions {
		if now.After(exp) {
			delete(a.sessions, k)
		}
	}
	a.sessionMu.Unlock()
	return token, nil
}

func (a *Admin) isValidSession(token string) bool {
	if token == "" {
		return false
	}
	now := a.now()
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	expiry, ok := a.sessions[token]
	if !ok || now.After(expiry) {
		delete(a.sessions, token)
		return false
	}
	return true
}

func (a *Admin) removeSession(token string) {
	if token == "" {
		return
	}
	a.sessionMu.Lock()
	delete(a.sessions, token)
	a.sessionMu.Unlock()
}

func (a *Admin) clearAllSessions() {
	a.sessionMu.Lock()
	a.sessions = make(map[string]time.Time)
	a.sessionMu.Unlock()
}

// --- Per-IP exponential-backoff login rate limiter ---

type loginAttempt struct {
	failures    int
	lockedUntil time.Time
	lastFail    time.Time
}

type loginLimiter struct {
	mu    sync.Mutex
	state map[string]*loginAttempt
	nowFn func() time.Time
}

func newLoginLimiter(nowFn func() time.Time) *loginLimiter {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &loginLimiter{
		state: make(map[string]*loginAttempt),
		nowFn: nowFn,
	}
}

func (l *loginLimiter) check(ip string) (bool, time.Duration) {
	now := l.nowFn()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pruneLocked(now)
	st := l.state[ip]
	if st == nil {
		return false, 0
	}
	if now.Before(st.lockedUntil) {
		return true, st.lockedUntil.Sub(now)
	}
	return false, 0
}

func (l *loginLimiter) fail(ip string) {
	now := l.nowFn()
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.state[ip]
	if st == nil {
		st = &loginAttempt{}
		l.state[ip] = st
	}
	st.failures++
	st.lastFail = now
	shift := st.failures - 1
	if shift > 5 { // 1<<5 s == 32s > loginMaxBackoff
		shift = 5
	}
	backoff := time.Second << uint(shift)
	if backoff > loginMaxBackoff {
		backoff = loginMaxBackoff
	}
	st.lockedUntil = now.Add(backoff)
}

func (l *loginLimiter) success(ip string) {
	l.mu.Lock()
	delete(l.state, ip)
	l.mu.Unlock()
}

func (l *loginLimiter) pruneLocked(now time.Time) {
	cutoff := now.Add(-loginPruneAge)
	for ip, st := range l.state {
		if st.lastFail.Before(cutoff) {
			delete(l.state, ip)
		}
	}
}

func clientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

func isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   isHTTPS(r),
		MaxAge:   int(sessionDuration.Seconds()),
		SameSite: http.SameSiteLaxMode,
	})
}

func clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   isHTTPS(r),
		MaxAge:   -1,
		SameSite: http.SameSiteLaxMode,
	})
}

func (a *Admin) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil || !a.isValidSession(cookie.Value) {
			writeJSONError(w, http.StatusUnauthorized, "未登录或会话已过期")
			return
		}
		next(w, r)
	}
}

func (a *Admin) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie(sessionCookieName)
	authed := err == nil && a.isValidSession(cookie.Value)
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": authed})
}

func (a *Admin) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if locked, retry := a.limiter.check(ip); locked {
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
		writeJSONError(w, http.StatusTooManyRequests, "登录尝试过于频繁，请稍后再试")
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if !a.cfg.VerifyAdminPassword(body.Password) {
		a.limiter.fail(ip)
		writeJSONError(w, http.StatusUnauthorized, "密码错误")
		return
	}
	a.limiter.success(ip)
	token, err := a.createSession()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "无法创建会话")
		return
	}
	setSessionCookie(w, r, token)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *Admin) handleLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookieName); err == nil {
		a.removeSession(cookie.Value)
	}
	clearSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *Admin) handlePassword(w http.ResponseWriter, r *http.Request) {
	var body struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if a.cfg.IsEnvManaged("admin_password_hash") {
		writeJSONError(w, http.StatusBadRequest, "密码由环境变量 QODER_ADMIN_PASSWORD 管理，无法在面板中修改")
		return
	}
	if !a.cfg.VerifyAdminPassword(body.CurrentPassword) {
		writeJSONError(w, http.StatusUnauthorized, "当前密码错误")
		return
	}
	if len(body.NewPassword) < 1 {
		writeJSONError(w, http.StatusBadRequest, "新密码不能为空")
		return
	}
	if err := a.cfg.UpdateAdminPassword(body.NewPassword); err != nil {
		if errors.Is(err, config.ErrPasswordEnvManaged) {
			writeJSONError(w, http.StatusBadRequest, "密码由环境变量 QODER_ADMIN_PASSWORD 管理，无法在面板中修改")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.clearAllSessions()
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
