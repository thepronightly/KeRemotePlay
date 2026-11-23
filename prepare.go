package main

// One-button flows.
//
// Host: "Make an invite code" → installs what is missing and sets Sunshine up with a
// single UAC prompt, logs the built-in Tailscale in through the browser (first time
// only), takes the invite key straight from the clipboard (first time only) and puts
// the invite code on the clipboard.
//
// Client: paste the code → installs Moonlight if missing (single UAC prompt), joins
// the host's network with the key in the code, pairs Moonlight and closes its pairing
// window by itself.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// waitFor polls cond until it holds or max passes. It gives up at once when the
// user goes back to the start (jobAbort).
func waitFor(cond func() bool, max time.Duration) bool {
	deadline := time.Now().Add(max)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) || jobAbort.Load() {
			return false
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// waitForPlain is waitFor without the abort check (for the abort itself).
func waitForPlain(cond func() bool, max time.Duration) bool {
	deadline := time.Now().Add(max)
	for !cond() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
	return true
}

// ---- host ----------------------------------------------------------------

var (
	phaseMu   sync.Mutex
	hostPhase string // "" | setup | login | key | done
)

func setHostPhase(p string) { phaseMu.Lock(); hostPhase = p; phaseMu.Unlock() }
func getHostPhase() string  { phaseMu.Lock(); defer phaseMu.Unlock(); return hostPhase }

// hostSetupReq lists the admin-only work the host still needs.
func hostSetupReq(withLegacy bool) elevReq {
	r := elevReq{Action: "setup", SID: currentUserSID()}
	for _, k := range []string{"sunshine", "vigembus"} {
		if components[k].Find() == "" {
			r.Install = append(r.Install, k)
		}
	}
	// New Sunshine login only when there is none or it is refused; a Sunshine
	// that is still starting (e.g. right after boot) is waited for instead.
	c := getConfig().Host
	switch {
	case sunshineExe() == "" || c.SunUser == "":
		r.User, r.Pass = "keremoteplay", randPassword(20)
	default:
		if st := sunCheckCreds(c.SunUser, c.SunPass); st == "bad" || st == "unset" {
			r.User, r.Pass = "keremoteplay", randPassword(20)
		}
	}
	if sunshineExe() != "" && sunServiceState().needsFix() {
		r.SunSvc = true
	}
	r.Firewall = !firewallRuleExists()
	r.Legacy = withLegacy && legacyNeedsCleanup()
	return r
}

// hostReady: an invite can be given out. The firewall rule is not required:
// without it Tailscale still connects, only through a relay.
func hostReady(v HostView) bool {
	return v.SunCreds == "ok" && v.TS.Running && v.AuthKeySet && v.Agent.Running && v.Bridge
}

func startHost() {
	startRelay()
	startSessionWatch()
}

func startHostPrepare() error { return runJob(L("Hazırlanıyor", "Getting ready"), hostPrepare) }

// hostPrepare takes the host from nothing to a ready invite code.
func hostPrepare(j *Job) (err error) {
	defer func() {
		if err != nil {
			setHostPhase("")
		}
		invalidateHostCaches()
	}()
	setHostPhase("setup")
	hostStartSunshine()
	req := hostSetupReq(true)
	if !req.empty() {
		if len(req.Install) > 0 {
			names := make([]string, len(req.Install))
			for i, k := range req.Install {
				names[i] = components[k].label()
			}
			j.Logf(L("Kurulacak: %s", "To install: %s"), strings.Join(names, ", "))
		}
		if err := elevate(j, req); err != nil {
			return err
		}
		invalidateHostCaches()
	}
	if req.User != "" {
		withConfig(func(c *Config) { c.Host.SunUser, c.Host.SunPass = req.User, req.Pass })
	}
	c := getConfig().Host
	j.Logf("%s", L("Sunshine bekleniyor...", "Waiting for Sunshine..."))
	last := ""
	if !waitFor(func() bool {
		st := sunCheckCreds(c.SunUser, c.SunPass)
		if st != last {
			logf(L("Sunshine durumu: %s (servis %+v)", "Sunshine state: %s (service %+v)"), st, sunServiceState())
			last = st
		}
		return st == "ok"
	}, 90*time.Second) {
		if st := sunCheckCreds(c.SunUser, c.SunPass); st == "bad" || st == "unset" {
			return errors.New(L("Sunshine şifresi değişmiş; tekrar dene, yenisi ayarlanır", "Sunshine's password changed; try again and a new one is set"))
		}
		return errors.New(L("Sunshine yanıt vermedi. Bilgisayarı yeniden başlatıp tekrar dene", "Sunshine did not answer. Restart the PC and try again"))
	}
	// Nobody stays paired from an earlier session (see session.go).
	if !sessionActive() {
		if err := sunUnpairAll(c.SunUser, c.SunPass); err != nil {
			logf(L("Eski eşleşmeler silinemedi: %v", "Could not remove old pairings: %v"), err)
		}
		connReset()
	}

	// Tailscale inside the app: the first time it asks for a browser login.
	setHostPhase("login")
	j.Logf("%s", L("Tailscale bağlanıyor...", "Connecting Tailscale..."))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	st, err := nodeStart(ctx, "host", "", func(url string) {
		j.Logf("%s", L("Tarayıcıda Tailscale açılıyor: Google, Microsoft ya da GitHub hesabınla giriş yap (sadece ilk seferde).",
			"Opening Tailscale in the browser: log in with your Google, Microsoft or GitHub account (first time only)."))
		_ = openURL(url)
	})
	if err != nil {
		return err
	}
	if c := getConfig().Host; c.Tailnet != "" && st.Tailnet != "" && st.Tailnet != c.Tailnet {
		// The key belongs to the other network; invites need one from this one.
		logf(L("Tailscale ağı değişti (%s → %s); yeni anahtar gerekiyor", "Tailscale network changed (%s → %s); a new key is needed"), c.Tailnet, st.Tailnet)
		withConfig(func(c *Config) { c.Host.AuthKey = "" })
	}
	if st.Tailnet != "" {
		withConfig(func(c *Config) { c.Host.Tailnet = st.Tailnet })
	}

	// Friends reach the pairing service and Sunshine only through the node.
	startAgent()
	if err := hostBridgeUp(); err != nil {
		return err
	}

	if getConfig().Host.AuthKey == "" {
		setHostPhase("key")
		if err := hostWaitKey(j); err != nil {
			return err
		}
	}
	setHostPhase("done")
	if inv := hostView().Invite; inv != "" {
		if clipWriteText(inv) == nil {
			j.Logf("%s", L("Davet kodu panoya kopyalandı. Arkadaşına yapıştırıp gönder.", "Invite code copied to the clipboard. Paste it to your friend."))
		}
	}
	return nil
}

// hostStartSunshine starts Sunshine's service if the app is allowed to; if not,
// the one-time setup does it.
func hostStartSunshine() {
	s := sunServiceState()
	if !s.Exists || !s.CanControl {
		return
	}
	if !s.Running {
		if err := sunServiceSet(true); err != nil {
			logf(L("Sunshine başlatılamadı: %v", "Could not start Sunshine: %v"), err)
			return
		}
	}
	waitFor(sunshineRunning, 20*time.Second)
}

func hostStopSunshine(j *Job) {
	s := sunServiceState()
	if !s.Running {
		return
	}
	if !s.CanControl {
		logf("%s", L("Sunshine kapatılamadı: izin yok", "Could not stop Sunshine: no permission"))
		return
	}
	j.Logf("%s", L("Sunshine kapatılıyor...", "Stopping Sunshine..."))
	if err := sunServiceSet(false); err != nil {
		logf(L("Sunshine kapatılamadı: %v", "Could not stop Sunshine: %v"), err)
		return
	}
	waitFor(func() bool { return !sunServiceState().Running }, 15*time.Second)
}

// hostWaitKey opens Tailscale's key page and picks the new key up from the
// clipboard as soon as it is copied (it can also be pasted into the app).
func hostWaitKey(j *Job) error {
	_ = openURL("https://login.tailscale.com/admin/settings/keys")
	j.Logf("%s", L("Tarayıcıda Tailscale anahtar sayfası açıldı. Anahtarı oluşturup Kopyala'ya basman yeterli.", "The Tailscale keys page is open in the browser. Make the key and press Copy, that is all."))
	deadline := time.Now().Add(20 * time.Minute)
	for time.Now().Before(deadline) && !jobAbort.Load() {
		if getConfig().Host.AuthKey != "" {
			return nil
		}
		if k := findAuthKey(clipReadText()); k != "" {
			if err := hostSetAuthKey(k); err == nil {
				j.Logf("%s", L("Anahtar panodan alındı.", "Key taken from the clipboard."))
				return nil
			}
		}
		time.Sleep(700 * time.Millisecond)
	}
	return errors.New(L("anahtar 20 dakika içinde gelmedi; tekrar dene", "no key arrived within 20 minutes; try again"))
}

// findAuthKey extracts a Tailscale auth key from arbitrary text.
func findAuthKey(s string) string {
	for _, f := range strings.Fields(s) {
		f = strings.Trim(f, "\"'`.,;")
		if strings.HasPrefix(f, "tskey-auth-") && len(f) > 20 {
			return f
		}
	}
	return ""
}

// findInvite extracts an invite code from arbitrary text (e.g. a chat message).
func findInvite(s string) string {
	i := strings.Index(s, invitePrefix)
	if i < 0 {
		return ""
	}
	rest := s[i:]
	end := strings.IndexFunc(rest, func(r rune) bool {
		return !(r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z')
	})
	if end > 0 {
		rest = rest[:end]
	}
	if _, err := decodeInvite(rest); err != nil {
		return ""
	}
	return rest
}

// ---- client --------------------------------------------------------------

// clientFwAsked: the optional firewall rule was asked for once in this run.
var clientFwAsked atomic.Bool

// clientInstall installs Moonlight if missing and adds the firewall rule for
// Tailscale's direct connections (one UAC prompt, only when something is missing).
// The rule alone is optional: without it the connection goes through a relay. So
// it is asked for once per run, and a "No" at the prompt does not stop playing.
func clientInstall(j *Job) error {
	req := elevReq{Action: "setup"}
	if components["moonlight"].Find() == "" {
		req.Install = append(req.Install, "moonlight")
	}
	req.Firewall = !firewallRuleExists() && (len(req.Install) > 0 || !clientFwAsked.Load())
	if req.empty() {
		return nil
	}
	if len(req.Install) > 0 {
		return elevate(j, req)
	}
	clientFwAsked.Store(true)
	if err := elevate(j, req); err != nil {
		logf(L("Güvenlik duvarı kuralı eklenemedi (bağlantı aracı sunucudan geçebilir): %v", "Could not add the firewall rule (the connection may go through a relay): %v"), err)
		j.Logf("%s", L("Güvenlik duvarı izni verilmedi; yine de bağlanılıyor.", "No firewall permission; connecting anyway."))
	}
	return nil
}
