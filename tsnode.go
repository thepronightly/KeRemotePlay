package main

// Tailscale runs inside KeRemotePlay (tsnet) instead of as a separate install.
// Only this process joins the network, not the PC: Sunshine and Moonlight reach
// each other through small port bridges on 127.0.0.1.
//
//	friend's PC: Moonlight ─▶ 127.0.0.1 ─▶ client bridge ══ tsnet ══▶ host bridge ─▶ 127.0.0.1 Sunshine
//
// The host's node keeps its login on disk (one browser login, the first time).
// A friend's node is ephemeral and kept in memory: it joins with the key from
// the invite code and disappears from the host's network once it goes offline.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tailscale.com/envknob"
	"tailscale.com/ipn/store/mem"
	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"
)

// WireGuard's UDP ports. Fixed so that one firewall rule covers every version
// of the exe; 41641 is left to an installed Tailscale. If a port is taken,
// tsnet picks a free one (then the connection may go through a relay).
const (
	nodePortHost   = 41645
	nodePortClient = 41646
)

func init() {
	// No log upload to Tailscale's servers.
	envknob.SetNoLogsNoSupport()
}

// netLayer is what the agent, the bridges and the client's HTTP calls use. In
// the app it is always the tsnet node; tests put the OS network in its place.
type netLayer interface {
	Dial(ctx context.Context, network, addr string) (net.Conn, error)
	Listen(network, addr string) (net.Listener, error)
	ListenPacket(network, addr string) (net.PacketConn, error)
}

type osNet struct{}

func (osNet) Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}
func (osNet) Listen(network, addr string) (net.Listener, error) { return net.Listen(network, addr) }
func (osNet) ListenPacket(network, addr string) (net.PacketConn, error) {
	return net.ListenPacket(network, addr)
}

var (
	nodeMu   sync.Mutex
	node     *tsnet.Server
	nodeRole string   // "host" | "client"
	netOver  netLayer // set by tests only
)

var errNoNode = newErr("Tailscale bağlantısı açık değil", "the Tailscale connection is not open")

// curNet returns the network to use: the running node, never the PC's own
// network (so nothing is ever opened on the LAN by accident).
func curNet() (netLayer, error) {
	nodeMu.Lock()
	defer nodeMu.Unlock()
	if netOver != nil {
		return netOver, nil
	}
	if node == nil {
		return nil, errNoNode
	}
	return node, nil
}

func netDial(ctx context.Context, network, addr string) (net.Conn, error) {
	n, err := curNet()
	if err != nil {
		return nil, err
	}
	return n.Dial(ctx, network, addr)
}

// netOpen: does ip:port answer over the node.
func netOpen(ip string, port int) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := netDial(ctx, "tcp", net.JoinHostPort(ip, strconv.Itoa(port)))
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func nodeHostname() string {
	h, _ := os.Hostname()
	var b strings.Builder
	for _, r := range strings.ToLower(h) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_' || r == ' ':
			b.WriteRune('-')
		}
	}
	if b.Len() == 0 {
		return "keremoteplay"
	}
	return "krp-" + strings.Trim(b.String(), "-")
}

// nodeStart brings this app onto the tailnet in the given role. The host logs
// in through the browser the first time (onLogin gets the link); a client
// joins with authKey. It returns once the node is running.
func nodeStart(ctx context.Context, role, authKey string, onLogin func(url string)) (TSStatus, error) {
	nodeMu.Lock()
	if node != nil && nodeRole == role {
		nodeMu.Unlock()
		return nodeStatusFresh(), nil
	}
	nodeMu.Unlock()
	nodeStop()

	dir := filepath.Join(dataDir(), "tsnet", role)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return TSStatus{}, err
	}
	s := &tsnet.Server{
		Dir:      dir,
		Hostname: nodeHostname(),
		Logf:     func(string, ...any) {},
		UserLogf: func(string, ...any) {}, // the login link is taken from the status instead
		Port:     nodePortHost,
	}
	if role == "client" {
		s.Port = nodePortClient
		s.Ephemeral = true
		s.Store = new(mem.Store)
		s.AuthKey = authKey
	}
	if err := s.Start(); err != nil {
		return TSStatus{}, fmt.Errorf(L("Tailscale başlatılamadı: %v", "could not start Tailscale: %v"), err)
	}
	nodeMu.Lock()
	node, nodeRole = s, role
	nodeMu.Unlock()
	tsInvalidate()

	// Open the browser login once (the link is repeated every few seconds).
	upCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		lc, err := s.LocalClient()
		if err != nil {
			return
		}
		opened := ""
		for upCtx.Err() == nil {
			if st, err := lc.Status(upCtx); err == nil && st.AuthURL != "" && st.AuthURL != opened && onLogin != nil {
				opened = st.AuthURL
				onLogin(st.AuthURL)
			}
			select {
			case <-upCtx.Done():
			case <-time.After(time.Second):
			}
		}
	}()
	if _, err := s.Up(upCtx); err != nil {
		nodeStop()
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			if role == "client" {
				return TSStatus{}, newErr("host'un ağına katılınamadı. Davet kodu eski olabilir; host'tan yeni kod iste",
					"could not join the host's network. The invite code may be old; ask the host for a new one")
			}
			return TSStatus{}, newErr("Tailscale girişi zamanında tamamlanmadı; tekrar dene", "the Tailscale login did not finish in time; try again")
		}
		if role == "client" && strings.Contains(err.Error(), "invalid key") {
			// Usually a one-off key: the first join used it up.
			logf(L("Tailscale bağlanamadı: %v", "Tailscale could not connect: %v"), err)
			return TSStatus{}, errKeyInvalid
		}
		return TSStatus{}, fmt.Errorf(L("Tailscale bağlanamadı: %v", "Tailscale could not connect: %v"), err)
	}
	st := nodeStatusFresh()
	logf(L("Tailscale bağlandı (%s): %s", "Tailscale connected (%s): %s"), role, st.SelfIP)
	return st, nil
}

// nodeStop takes this app off the tailnet (an ephemeral client node is then
// removed from the host's network by Tailscale after a while).
func nodeStop() {
	nodeMu.Lock()
	s := node
	node, nodeRole = nil, ""
	nodeMu.Unlock()
	if s != nil {
		_ = s.Close()
		logf("%s", L("Tailscale bağlantısı kapatıldı", "Tailscale connection closed"))
	}
	tsInvalidate()
}

// ---- status ----------------------------------------------------------------

type TSPeer struct {
	HostName string `json:"hostName"`
	IP       string `json:"ip"`
	Online   bool   `json:"online"`
}

type TSStatus struct {
	Running      bool     `json:"running"`
	BackendState string   `json:"backendState"`
	SelfIP       string   `json:"selfIP"`
	Tailnet      string   `json:"tailnet"`
	Peers        []TSPeer `json:"-"`
}

func (s TSStatus) Peer(ip string) (TSPeer, bool) {
	for _, p := range s.Peers {
		if p.IP == ip {
			return p, true
		}
	}
	return TSPeer{}, false
}

func nodeStatusFresh() TSStatus {
	nodeMu.Lock()
	s := node
	nodeMu.Unlock()
	if s == nil {
		return TSStatus{}
	}
	lc, err := s.LocalClient()
	if err != nil {
		return TSStatus{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	st, err := lc.Status(ctx)
	if err != nil {
		return TSStatus{}
	}
	out := TSStatus{BackendState: st.BackendState}
	if st.Self != nil {
		for _, a := range st.Self.TailscaleIPs {
			if a.Is4() {
				out.SelfIP = a.String()
			}
		}
	}
	out.Running = st.BackendState == "Running" && out.SelfIP != ""
	if st.CurrentTailnet != nil {
		out.Tailnet = st.CurrentTailnet.Name
	}
	for _, p := range st.Peer {
		tp := TSPeer{HostName: p.HostName, Online: p.Online}
		for _, a := range p.TailscaleIPs {
			if a.Is4() {
				tp.IP = a.String()
			}
		}
		out.Peers = append(out.Peers, tp)
	}
	return out
}

var (
	tsCacheMu sync.Mutex
	tsCache   TSStatus
	tsCacheAt time.Time
)

func tsStatus(maxAge time.Duration) TSStatus {
	tsCacheMu.Lock()
	defer tsCacheMu.Unlock()
	if time.Since(tsCacheAt) < maxAge {
		return tsCache
	}
	tsCache, tsCacheAt = nodeStatusFresh(), time.Now()
	return tsCache
}

func tsInvalidate() {
	tsCacheMu.Lock()
	tsCacheAt = time.Time{}
	tsCacheMu.Unlock()
}

// tsWaitPeer waits until ip shows up online on the node's network.
func tsWaitPeer(ip string, max time.Duration) (TSStatus, bool) {
	var st TSStatus
	ok := waitFor(func() bool {
		st = nodeStatusFresh()
		p, found := st.Peer(ip)
		return st.Running && found && p.Online
	}, max)
	tsInvalidate()
	return st, ok
}

// errKeyInvalid: the auth key in the invite code no longer works. Each join
// uses the key again, so a key made without "Reusable" works only once.
var errKeyInvalid = newErr("davet kodundaki Tailscale anahtarı artık geçerli değil (büyük ihtimalle tek kullanımlık ya da süresi dolmuş). Host, Tailscale'de \"Reusable\" açık yeni bir anahtar oluşturup Ayarlar'dan girmeli, sonra yeni kodu göndermeli",
	"the Tailscale key in the invite code is no longer valid (most likely one-off or expired). The host should make a new key with \"Reusable\" on in Tailscale, enter it in Settings and send the new code")

// ---- ping ------------------------------------------------------------------

type PingResult struct {
	OK     bool   `json:"ok"`
	Ms     int    `json:"ms"`
	Direct bool   `json:"direct"`
	Via    string `json:"via"`
	Kind   string `json:"kind"` // direct | peer-relay | derp
	Error  string `json:"error,omitempty"`
	At     int64  `json:"at"`
}

// nodePing pings ip a few times over Tailscale and reports the best round trip
// and the path the last one took (direct, peer relay or a DERP relay server).
func nodePing(ip string) PingResult {
	r := PingResult{At: time.Now().Unix()}
	nodeMu.Lock()
	s := node
	nodeMu.Unlock()
	addr, err := netip.ParseAddr(ip)
	if s == nil || err != nil {
		r.Error = errNoNode.Error()
		return r
	}
	lc, err := s.LocalClient()
	if err != nil {
		r.Error = err.Error()
		return r
	}
	best := -1.0
	for i := 0; i < 4; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		pr, err := lc.Ping(ctx, addr, tailcfg.PingDisco)
		cancel()
		if err != nil || pr.Err != "" {
			if err == nil {
				err = errors.New(pr.Err)
			}
			r.Error = err.Error()
			continue
		}
		if best < 0 || pr.LatencySeconds < best {
			best = pr.LatencySeconds
		}
		r.OK, r.Error = true, ""
		switch {
		case pr.Endpoint != "":
			r.Kind, r.Direct, r.Via = "direct", true, pr.Endpoint
		case pr.PeerRelay != "":
			r.Kind, r.Direct, r.Via = "peer-relay", false, pr.PeerRelay
		default:
			r.Kind, r.Direct, r.Via = "derp", false, "DERP("+pr.DERPRegionCode+")"
		}
		time.Sleep(300 * time.Millisecond)
	}
	if r.OK {
		r.Ms = int(best*1000 + 0.5)
	}
	return r
}

// ---- port bridges ----------------------------------------------------------

// Sunshine's ports as offsets from its base port (47989 by default).
var (
	sunTCPOffsets = []int{-5, 0, 21} // HTTPS, HTTP, RTSP
	sunUDPOffsets = []int{9, 10, 11} // video, control, audio
)

type bridge struct {
	mu      sync.Mutex
	closers []io.Closer
	base    int
	peer    string
}

func (b *bridge) add(c io.Closer) { b.mu.Lock(); b.closers = append(b.closers, c); b.mu.Unlock() }

func (b *bridge) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	cs := b.closers
	b.closers = nil
	b.mu.Unlock()
	for _, c := range cs {
		_ = c.Close()
	}
}

// startHostBridge forwards Sunshine's ports from the node to the local Sunshine
// (at local, 127.0.0.1 in the app).
func startHostBridge(n netLayer, selfIP string, base int, local string) (*bridge, error) {
	b := &bridge{base: base}
	for _, o := range sunTCPOffsets {
		p := strconv.Itoa(base + o)
		ln, err := n.Listen("tcp", ":"+p)
		if err != nil {
			b.Close()
			return nil, err
		}
		b.add(ln)
		go bridgeAccept(ln, func(ctx context.Context) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", net.JoinHostPort(local, p))
		})
	}
	for _, o := range sunUDPOffsets {
		p := strconv.Itoa(base + o)
		pc, err := n.ListenPacket("udp", net.JoinHostPort(selfIP, p))
		if err != nil {
			b.Close()
			return nil, err
		}
		b.add(pc)
		go bridgeUDP(pc, func(ctx context.Context) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "udp", net.JoinHostPort(local, p))
		})
	}
	return b, nil
}

// errPortsTaken: the client's Sunshine ports are in use (usually by a Sunshine
// running on the friend's own PC).
var errPortsTaken = newErr("bu bilgisayarda Sunshine'ın portları dolu (burada da Sunshine açık olabilir). Kapatıp tekrar dene",
	"Sunshine's ports are in use on this PC (Sunshine may be running here too). Close it and try again")

// startClientBridge forwards 127.0.0.1's Sunshine ports to the host over the node.
func startClientBridge(n netLayer, hostIP string, base int) (*bridge, error) {
	b := &bridge{base: base, peer: hostIP}
	dial := func(network, p string) func(ctx context.Context) (net.Conn, error) {
		return func(ctx context.Context) (net.Conn, error) { return n.Dial(ctx, network, net.JoinHostPort(hostIP, p)) }
	}
	for _, o := range sunTCPOffsets {
		p := strconv.Itoa(base + o)
		ln, err := net.Listen("tcp", net.JoinHostPort(loopFor(hostIP), p))
		if err != nil {
			b.Close()
			return nil, errPortsTaken
		}
		b.add(ln)
		go bridgeAccept(ln, dial("tcp", p))
	}
	for _, o := range sunUDPOffsets {
		p := strconv.Itoa(base + o)
		pc, err := net.ListenPacket("udp", net.JoinHostPort(loopFor(hostIP), p))
		if err != nil {
			b.Close()
			return nil, errPortsTaken
		}
		b.add(pc)
		go bridgeUDP(pc, dial("udp", p))
	}
	return b, nil
}

func bridgeAccept(ln net.Listener, dial func(ctx context.Context) (net.Conn, error)) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			d, err := dial(ctx)
			cancel()
			if err != nil {
				logf(L("Köprü: bağlanılamadı: %v", "Bridge: could not connect: %v"), err)
				return
			}
			defer d.Close()
			done := make(chan struct{}, 2)
			go func() { _, _ = io.Copy(d, c); done <- struct{}{} }()
			go func() { _, _ = io.Copy(c, d); done <- struct{}{} }()
			<-done
		}()
	}
}

// udpSockBuf is the socket buffer for the bridge's own UDP sockets. Sunshine
// sends each frame as a burst of hundreds of packets (a key frame can be
// several hundred KB); Windows' default 64 KB buffer overflows before the
// bridge has passed them on, and the lost packets show as a broken picture.
// Sunshine and Moonlight use large buffers on their sockets for the same reason.
const udpSockBuf = 8 << 20

func growUDPBuf(c any) {
	if s, ok := c.(interface {
		SetReadBuffer(int) error
		SetWriteBuffer(int) error
	}); ok {
		_ = s.SetReadBuffer(udpSockBuf)
		_ = s.SetWriteBuffer(udpSockBuf)
	}
}

// bridgeUDP relays datagrams: each sender gets its own outgoing socket and the
// replies on it go back to that sender. Idle flows expire after 30 s.
func bridgeUDP(pc net.PacketConn, dial func(ctx context.Context) (net.Conn, error)) {
	growUDPBuf(pc) // only the OS sockets have buffers to grow; Tailscale's are skipped
	type flow struct{ c net.Conn }
	var mu sync.Mutex
	flows := map[string]*flow{}
	var closed atomic.Bool
	defer func() {
		closed.Store(true)
		mu.Lock()
		for _, f := range flows {
			f.c.Close()
		}
		mu.Unlock()
	}()
	buf := make([]byte, 65535)
	for {
		n, src, err := pc.ReadFrom(buf)
		if err != nil {
			return
		}
		key := src.String()
		mu.Lock()
		f := flows[key]
		if f == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			c, err := dial(ctx)
			cancel()
			if err != nil {
				mu.Unlock()
				continue
			}
			growUDPBuf(c)
			f = &flow{c: c}
			flows[key] = f
			go func() {
				b := make([]byte, 65535)
				for {
					_ = f.c.SetReadDeadline(time.Now().Add(30 * time.Second))
					m, err := f.c.Read(b)
					if err != nil {
						mu.Lock()
						if flows[key] == f {
							delete(flows, key)
						}
						mu.Unlock()
						f.c.Close()
						return
					}
					if closed.Load() {
						return
					}
					_, _ = pc.WriteTo(b[:m], src)
				}
			}()
		}
		mu.Unlock()
		_, _ = f.c.Write(buf[:n])
	}
}

// ---- the bridges in use ---------------------------------------------------

var (
	brMu         sync.Mutex
	curHostBridge   *bridge
	curClientBridge *bridge
)

// hostBridgeUp starts the host bridge if it is not running.
func hostBridgeUp() error {
	brMu.Lock()
	defer brMu.Unlock()
	if curHostBridge != nil {
		return nil
	}
	n, err := curNet()
	if err != nil {
		return err
	}
	st := nodeStatusFresh()
	b, err := startHostBridge(n, st.SelfIP, sunshineUIPort()-1, "127.0.0.1")
	if err != nil {
		return fmt.Errorf(L("Sunshine köprüsü açılamadı: %v", "could not open the Sunshine bridge: %v"), err)
	}
	curHostBridge = b
	logf(L("Sunshine köprüsü açık (taban port %d)", "Sunshine bridge open (base port %d)"), b.base)
	return nil
}

// clientBridgeUp makes 127.0.0.1 lead to the host's Sunshine (base port base).
func clientBridgeUp(hostIP string, base int) error {
	brMu.Lock()
	defer brMu.Unlock()
	if curClientBridge != nil && curClientBridge.peer == hostIP && curClientBridge.base == base {
		return nil
	}
	curClientBridge.Close()
	curClientBridge = nil
	n, err := curNet()
	if err != nil {
		return err
	}
	b, err := startClientBridge(n, hostIP, base)
	if err != nil {
		return err
	}
	curClientBridge = b
	logf(L("Sunshine köprüsü açık: 127.0.0.1 → %s (taban port %d)", "Sunshine bridge open: 127.0.0.1 → %s (base port %d)"), hostIP, base)
	return nil
}

func bridgesDown() {
	brMu.Lock()
	curHostBridge.Close()
	curClientBridge.Close()
	curHostBridge, curClientBridge = nil, nil
	brMu.Unlock()
}




// loopFor is the local address of the client bridge for a host: 127 plus the
// last three parts of the host's Tailscale address (100.93.189.94 →
// 127.93.189.94). Moonlight remembers PCs by address, so a plain 127.0.0.1 can
// match an old, dead entry (a test Sunshine, an earlier host) and hang; each
// host getting its own loopback address avoids that. All of 127/8 is loopback.
func loopFor(hostIP string) string {
	a, err := netip.ParseAddr(hostIP)
	if err != nil || !a.Is4() {
		return "127.0.0.1"
	}
	b := a.As4()
	if b[0] == 127 {
		return a.String()
	}
	return netip.AddrFrom4([4]byte{127, b[1], b[2], b[3]}).String()
}

// mlHost is the address Moonlight uses: the local end of the client bridge,
// always with the port, so Moonlight never falls back to an old entry.
func mlHost(hostIP string, base int) string {
	return net.JoinHostPort(loopFor(hostIP), strconv.Itoa(sunPortOr(base)))
}
