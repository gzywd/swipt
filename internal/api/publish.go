package api

import (
	"context"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	E "github.com/sagernet/sing/common/exceptions"
	"github.com/swipt-automation/swipt/internal/cloudflare"
	"github.com/swipt-automation/swipt/internal/netwatch"
	"github.com/swipt-automation/swipt/internal/tailscale"
	"golang.org/x/crypto/ssh"
)

const tailnetPort = 80

// The local API is published on the trusted home network only, and stays off by
// default. Two conditions have to hold: the device holds an IPv4 address inside
// homeNetworkCIDR, and the router serving that network answers with
// homeRouterFingerprint. The listener is closed again as soon as either one stops
// holding, so leaving the network does not leave anything listening behind.
//
// The Wi-Fi SSID is deliberately not the identifier. Reading it needs the
// com.apple.developer.networking.wifi-info entitlement, and an SSID can be cloned
// by another access point, while the router host key cannot.
const (
	homeNetworkCIDR       = "192.168.31.0/24"
	homeRouterAddress     = "192.168.31.1:22222"
	homeRouterFingerprint = "SHA256:OmbW61ch2gJBrSVyCbT+reQTYHGoU2AJH6U9Rd6/gQE"
	homeRouterTimeout     = 3 * time.Second
	homeSettleDelay       = 2 * time.Second
	homeRecheckInterval   = 5 * time.Minute
)

// homeIPv4 answers the device's address on the home network, or nil when the
// device is anywhere else.
func homeIPv4() net.IP {
	_, network, err := net.ParseCIDR(homeNetworkCIDR)
	if err != nil {
		return nil
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			if ip4 := ipNet.IP.To4(); ip4 != nil && network.Contains(ip4) {
				return ip4
			}
		}
	}
	return nil
}

var errHomeHostKeyRead = E.New("home router host key read")

// isHomeRouter identifies the router that serves the home network. Another
// network may reuse 192.168.31.0/24, but it does not have this host key, so the
// local API stays off there as well.
func isHomeRouter() bool {
	conn, err := net.DialTimeout("tcp", homeRouterAddress, homeRouterTimeout)
	if err != nil {
		return false
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(homeRouterTimeout))
	var fingerprint string
	config := &ssh.ClientConfig{
		User: "swipt",
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			fingerprint = ssh.FingerprintSHA256(key)
			return errHomeHostKeyRead
		},
		Timeout: homeRouterTimeout,
	}
	_, _, _, _ = ssh.NewClientConn(conn, homeRouterAddress, config)
	return fingerprint == homeRouterFingerprint
}

const (
	NetworkLocal      = "the local network"
	NetworkCloudflare = "Cloudflare"
	NetworkTailscale  = "Tailscale"
)

type PublishError struct {
	Local      error
	Cloudflare error
	Tailscale  error
}

func (e *PublishError) Error() string {
	return E.Errors(e.Cloudflare, e.Tailscale, e.Local).Error()
}

func (e *PublishError) Unwrap() []error {
	return []error{e.Cloudflare, e.Tailscale, e.Local}
}

type Publication struct {
	LocalNetwork      bool
	Port              int
	LocalNetworkToken string
	Cloudflare        *cloudflare.Tunnel
	CloudflarePath    string
	CloudflareToken   string
	Tailscale         *tailscale.Node
	TailscaleToken    string
}

func (p *Publication) Empty() bool {
	return p == nil || !p.LocalNetwork && p.Cloudflare == nil && p.Tailscale == nil
}

type published struct {
	access            sync.Mutex
	local             net.Listener
	localPort         int
	localHost         string
	localPublication  *Publication
	localCredential   *Credential
	homeCancel        context.CancelFunc
	cloudflare        *cloudflare.Tunnel
	tunnel            net.Listener
	tunnelPath        string
	tunnelCredential  *Credential
	tailnetNode       *tailscale.Node
	tailnet           net.Listener
	tailnetCredential *Credential
}

func (s *Server) servePublished(listener net.Listener, prefix string, credential *Credential, name string) {
	if err := s.Serve(listener, prefix, credential); err != nil {
		err = E.Cause(err, "api: serve on ", name)
		s.options.Logger.Error(err)
		if s.options.OnPublishFailed != nil {
			s.options.OnPublishFailed(name, err)
		}
	}
}

// applyLocalLocked opens, keeps or closes the local listener according to the
// publication and the trusted home network. The caller holds published.access.
func (s *Server) applyLocalLocked() error {
	state := &s.published
	publication := state.localPublication
	if publication == nil || !publication.LocalNetwork {
		s.closeLocalLocked()
		return nil
	}
	host := homeIPv4()
	if host == nil {
		if state.local != nil {
			s.options.Logger.Info("api: left the home network, the local API is closed")
		}
		s.closeLocalLocked()
		return nil
	}
	if !isHomeRouter() {
		if state.local != nil {
			s.options.Logger.Info("api: the home router did not answer, the local API is closed")
		}
		s.closeLocalLocked()
		return nil
	}
	address := net.JoinHostPort(host.String(), strconv.Itoa(publication.Port))
	authenticates := publication.LocalNetworkToken != ""
	if state.local != nil {
		if state.localHost == address && (state.localCredential != nil) == authenticates {
			if state.localCredential != nil {
				state.localCredential.SetToken(publication.LocalNetworkToken)
			}
			return nil
		}
		s.closeLocalLocked()
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return E.Cause(err, "api: listen on port ", publication.Port)
	}
	state.local, state.localPort, state.localHost = listener, publication.Port, address
	if authenticates {
		state.localCredential = s.NewCredential(publication.LocalNetworkToken)
	}
	s.options.Logger.Info("api: the local API is open on ", address)
	go s.servePublished(listener, "", state.localCredential, NetworkLocal)
	return nil
}

func (s *Server) closeLocalLocked() {
	state := &s.published
	closeListener(state.local)
	state.local, state.localPort, state.localHost, state.localCredential = nil, 0, "", nil
}

// startHomeWatchLocked runs the network watcher for as long as the local API is
// published, and stops it otherwise. The caller holds published.access.
func (s *Server) startHomeWatchLocked() {
	state := &s.published
	wanted := state.localPublication != nil && state.localPublication.LocalNetwork && !s.closed
	if !wanted {
		if state.homeCancel != nil {
			state.homeCancel()
			state.homeCancel = nil
		}
		return
	}
	if state.homeCancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	state.homeCancel = cancel
	go s.watchHome(ctx)
}

// watchHome re-evaluates the trusted home network whenever the routing table
// changes, and once every homeRecheckInterval in case an event is missed. The
// listener is closed when the device is anywhere else.
func (s *Server) watchHome(ctx context.Context) {
	changes, err := netwatch.Watch(ctx)
	if err != nil {
		s.options.Logger.Error(E.Cause(err, "api: watch the network"))
		changes = nil
	}
	ticker := time.NewTicker(homeRecheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-changes:
			if !ok {
				return
			}
			if !settleHomeWatch(ctx, changes) {
				return
			}
			if !s.recheckHome() {
				return
			}
		case <-ticker.C:
			if !s.recheckHome() {
				return
			}
		}
	}
}

// settleHomeWatch waits for the routing table to stop changing, so the address
// and the router are checked once the new network is usable.
func settleHomeWatch(ctx context.Context, changes <-chan struct{}) bool {
	timer := time.NewTimer(homeSettleDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case _, ok := <-changes:
			if !ok {
				return false
			}
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(homeSettleDelay)
		case <-timer.C:
			return true
		}
	}
}

func (s *Server) recheckHome() bool {
	state := &s.published
	state.access.Lock()
	defer state.access.Unlock()
	if s.closed || state.localPublication == nil || !state.localPublication.LocalNetwork {
		return false
	}
	if err := s.applyLocalLocked(); err != nil {
		s.options.Logger.Error(err)
		if s.options.OnPublishFailed != nil {
			s.options.OnPublishFailed(NetworkLocal, err)
		}
	}
	return true
}

func (s *Server) Publish(publication *Publication) error {
	state := &s.published
	state.access.Lock()
	defer state.access.Unlock()
	if publication.Empty() {
		state.localPublication = nil
		s.startHomeWatchLocked()
		s.closeLocalLocked()
		closeListener(state.tunnel)
		closeListener(state.tailnet)
		state.cloudflare, state.tunnel, state.tunnelPath = nil, nil, ""
		state.tailnetNode, state.tailnet, state.tailnetCredential = nil, nil, nil
		return nil
	}
	state.localPublication = publication
	s.startHomeWatchLocked()

	var cloudflareErr error
	tunnelPath := strings.TrimSuffix(publication.CloudflarePath, "/")
	if publication.Cloudflare != nil {
		switch {
		case publication.CloudflareToken == "":
			cloudflareErr = E.New("cloudflare: missing token")
		case tunnelPath != "" && !strings.HasPrefix(tunnelPath, "/"):
			cloudflareErr = E.New("cloudflare: invalid path ", publication.CloudflarePath)
		}
	}
	if publication.Cloudflare == nil || cloudflareErr != nil || state.cloudflare != publication.Cloudflare || state.tunnelPath != tunnelPath {
		closeListener(state.tunnel)
		state.cloudflare, state.tunnel, state.tunnelPath = nil, nil, ""
	}
	if publication.Cloudflare != nil && cloudflareErr == nil {
		if state.tunnelCredential == nil {
			state.tunnelCredential = s.NewCredential(publication.CloudflareToken)
		}
		state.tunnelCredential.SetToken(publication.CloudflareToken)
		if state.tunnel == nil {
			listener, err := publication.Cloudflare.Listen()
			if err != nil {
				cloudflareErr = err
			} else {
				state.cloudflare, state.tunnel, state.tunnelPath = publication.Cloudflare, listener, tunnelPath
				go s.servePublished(listener, tunnelPath, state.tunnelCredential, NetworkCloudflare)
			}
		}
	}

	var tailscaleErr error
	authenticatesTailnet := publication.TailscaleToken != ""
	if publication.Tailscale == nil || state.tailnetNode != publication.Tailscale || (state.tailnetCredential != nil) != authenticatesTailnet {
		closeListener(state.tailnet)
		state.tailnetNode, state.tailnet, state.tailnetCredential = nil, nil, nil
	}
	if publication.Tailscale != nil {
		if state.tailnet == nil {
			listener, err := publication.Tailscale.Listen(tailnetPort)
			if err != nil {
				tailscaleErr = err
			} else {
				state.tailnetNode, state.tailnet = publication.Tailscale, listener
				if authenticatesTailnet {
					state.tailnetCredential = s.NewCredential(publication.TailscaleToken)
				}
				go s.servePublished(listener, "", state.tailnetCredential, NetworkTailscale)
			}
		} else if state.tailnetCredential != nil {
			state.tailnetCredential.SetToken(publication.TailscaleToken)
		}
	}

	localErr := s.applyLocalLocked()

	if cloudflareErr == nil && tailscaleErr == nil && localErr == nil {
		return nil
	}
	return &PublishError{Local: localErr, Cloudflare: cloudflareErr, Tailscale: tailscaleErr}
}

func closeListener(listener net.Listener) {
	if listener != nil {
		_ = listener.Close()
	}
}
