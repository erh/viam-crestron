package crestron

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// DiscoveryPort is the UDP port Crestron devices answer autodiscovery on (the
// same probe Crestron Toolbox's "Device Discovery" sends).
const DiscoveryPort = 41794

// Device is one Crestron device that answered an autodiscovery probe.
type Device struct {
	IP          string `json:"ip"`
	Hostname    string `json:"hostname"`
	Description string `json:"description"` // e.g. "CP4-R Cntrl Eng [v2.8000.00056 ...]"
}

// discoveryProbe is the autodiscovery request: a 0x14 header followed by our
// (empty) hostname padded to 256 bytes. Devices reply with 0x15, their
// hostname at offset 10 and a model/firmware description at offset 266.
func discoveryProbe() []byte {
	p := make([]byte, 10+256)
	copy(p, []byte{0x14, 0x00, 0x00, 0x00, 0x01, 0x04, 0x00, 0x03, 0x00, 0x00})
	return p
}

func parseDiscoveryReply(b []byte) (hostname, desc string, ok bool) {
	if len(b) < 11 || b[0] != 0x15 {
		return "", "", false
	}
	hostname = cstr(b[10:min(len(b), 10+256)])
	if len(b) > 266 {
		desc = cstr(b[266:])
	}
	return hostname, desc, true
}

func cstr(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return strings.TrimSpace(string(b))
}

// broadcastAddrs returns the limited broadcast address plus the directed
// broadcast address of every up, non-loopback IPv4 interface. Sending to each
// is needed on multi-homed hosts, where 255.255.255.255 only leaves through
// the default-route interface.
func broadcastAddrs() []net.IP {
	out := []net.IP{net.IPv4bcast}
	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 || ifc.Flags&net.FlagBroadcast == 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipn.IP.To4()
			mask := ipn.Mask
			if ip4 == nil || len(mask) != net.IPv4len {
				continue
			}
			bc := make(net.IP, net.IPv4len)
			for i := range ip4 {
				bc[i] = ip4[i] | ^mask[i]
			}
			out = append(out, bc)
		}
	}
	return out
}

// expandTargets turns IPs and CIDRs ("10.1.30.0/24") into unicast probe
// addresses. Unicast probes reach processors on other subnets, which
// broadcasts cannot. Subnets larger than /22 are rejected.
func expandTargets(targets []string) ([]net.IP, error) {
	var out []net.IP
	for _, t := range targets {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		if !strings.Contains(t, "/") {
			ip := net.ParseIP(t).To4()
			if ip == nil {
				return nil, fmt.Errorf("bad discovery target %q", t)
			}
			out = append(out, ip)
			continue
		}
		_, n, err := net.ParseCIDR(t)
		if err != nil {
			return nil, fmt.Errorf("bad discovery target %q: %w", t, err)
		}
		ones, bits := n.Mask.Size()
		if bits != 32 || ones < 22 {
			return nil, fmt.Errorf("discovery target %q: only IPv4 subnets of /22 or smaller", t)
		}
		base := n.IP.To4()
		count := 1 << (32 - ones)
		for i := 1; i < count-1 || count <= 2 && i < count; i++ {
			v := uint32(base[0])<<24 | uint32(base[1])<<16 | uint32(base[2])<<8 | uint32(base[3])
			v += uint32(i)
			out = append(out, net.IPv4(byte(v>>24), byte(v>>16), byte(v>>8), byte(v)).To4())
		}
	}
	return out, nil
}

// Discover broadcasts a Crestron autodiscovery probe on every IPv4 interface,
// plus a unicast probe to every address in targets (IPs or CIDRs), and
// collects replies for wait. Every Crestron device answers (processors, touch
// panels, DMs), so callers filter the result.
func Discover(ctx context.Context, wait time.Duration, targets ...string) ([]Device, error) {
	unicast, err := expandTargets(targets)
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	probe := discoveryProbe()
	var sent int
	var lastErr error
	for _, bc := range append(broadcastAddrs(), unicast...) {
		if _, err := conn.WriteToUDP(probe, &net.UDPAddr{IP: bc, Port: DiscoveryPort}); err != nil {
			lastErr = err
			continue
		}
		sent++
	}
	if sent == 0 {
		return nil, fmt.Errorf("sending discovery probe: %w", lastErr)
	}

	deadline := time.Now().Add(wait)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetReadDeadline(deadline)

	seen := map[string]Device{}
	buf := make([]byte, 2048)
	for {
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				break
			}
			return nil, err
		}
		host, desc, ok := parseDiscoveryReply(buf[:n])
		if !ok {
			continue
		}
		ip := from.IP.String()
		seen[ip] = Device{IP: ip, Hostname: host, Description: desc}
	}

	out := make([]Device, 0, len(seen))
	for _, d := range seen {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].IP < out[j].IP })
	return out, ctx.Err()
}

// likelyHome reports whether a device's description looks like a Crestron
// Home processor (CP4-R / MC4-R), so those are tried first.
func likelyHome(d Device) bool {
	s := strings.ToUpper(d.Description + " " + d.Hostname)
	return strings.Contains(s, "CP4") || strings.Contains(s, "MC4") || strings.Contains(s, "HOME")
}

// FindProcessor discovers Crestron devices and returns the first one that
// accepts token on its /cws/api/login endpoint, along with everything that
// answered discovery (useful for diagnostics when none matches).
func FindProcessor(ctx context.Context, token string, wait time.Duration, targets ...string) (Device, []Device, error) {
	devs, err := Discover(ctx, wait, targets...)
	if err != nil {
		return Device{}, devs, err
	}
	if len(devs) == 0 {
		return Device{}, nil, errors.New("no Crestron devices answered discovery")
	}
	cands := append([]Device(nil), devs...)
	sort.SliceStable(cands, func(i, j int) bool { return likelyHome(cands[i]) && !likelyHome(cands[j]) })

	var errs []string
	for _, d := range cands {
		lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := New(d.IP, token).Login(lctx)
		cancel()
		if err == nil {
			return d, devs, nil
		}
		errs = append(errs, fmt.Sprintf("%s (%s): %v", d.IP, d.Description, err))
	}
	return Device{}, devs, fmt.Errorf("no discovered device accepted the token: %s", strings.Join(errs, "; "))
}

// ResolveHost returns host if set; otherwise it discovers the processor. With
// a token the device that accepts it wins; without one (SSH/SFTP tools) the
// single CP4/MC4-looking device is used.
func ResolveHost(ctx context.Context, host, token string) (string, error) {
	if host != "" {
		return host, nil
	}
	if token != "" {
		d, _, err := FindProcessor(ctx, token, 3*time.Second)
		if err != nil {
			return "", fmt.Errorf("discovering processor (pass -host to skip): %w", err)
		}
		return d.IP, nil
	}
	devs, err := Discover(ctx, 3*time.Second)
	if err != nil {
		return "", fmt.Errorf("discovering processor (pass -host to skip): %w", err)
	}
	var homes []Device
	for _, d := range devs {
		if likelyHome(d) {
			homes = append(homes, d)
		}
	}
	if len(homes) != 1 {
		return "", fmt.Errorf("found %d likely processors among %d Crestron devices %v; pass -host", len(homes), len(devs), devs)
	}
	return homes[0].IP, nil
}

// LoginProbe is the result of trying the token against one address.
type LoginProbe struct {
	IP    string `json:"ip"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// ProbeLogin tries the token's /cws/api/login on every address in targets (IPs
// or CIDRs) over HTTPS, which crosses routers and firewalls that drop
// UDP discovery. Hosts that don't accept a TCP connection on 443 are omitted.
func ProbeLogin(ctx context.Context, token string, targets ...string) ([]LoginProbe, error) {
	ips, err := expandTargets(targets)
	if err != nil {
		return nil, err
	}
	var (
		mu  sync.Mutex
		out []LoginProbe
		wg  sync.WaitGroup
		sem = make(chan struct{}, 32)
	)
	for _, ip := range ips {
		ip := ip.String()
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			d := net.Dialer{Timeout: 2 * time.Second}
			conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip, "443"))
			if err != nil {
				return
			}
			conn.Close()
			lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			p := LoginProbe{IP: ip}
			if err := New(ip, token).Login(lctx); err != nil {
				p.Error = truncate(stripHTML(err.Error()), 600)
			} else {
				p.OK = true
			}
			mu.Lock()
			out = append(out, p)
			mu.Unlock()
		}()
	}
	wg.Wait()
	sort.Slice(out, func(i, j int) bool { return out[i].IP < out[j].IP })
	return out, ctx.Err()
}

var htmlTag = regexp.MustCompile(`(?s)<script.*?</script>|<style.*?</style>|<[^>]*>`)

// stripHTML reduces an HTML error page to its visible text.
func stripHTML(s string) string {
	return strings.Join(strings.Fields(htmlTag.ReplaceAllString(s, " ")), " ")
}
