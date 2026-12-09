package api

import (
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	E "github.com/sagernet/sing/common/exceptions"
	"github.com/swipt-automation/swipt/internal/cloudflare"
	"github.com/swipt-automation/swipt/internal/tailscale"
	"golang.org/x/crypto/ssh"
)

const tailnetPort = 80

// loopbackHost is the only address the on-device API binds to, so no other
// machine can reach it.
const loopbackHost = "127.0.0.1"

// homeNetworkCIDR is the only network the local API may listen on.
const homeNetworkCIDR = "192.168.31.0/24"

// homeIPv4 answers the device's address on the home network, or nil when the
// device is anywhere else. The local API binds to this address only, so the
// port stops accepting connections as soon as the device leaves the network.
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

// homeRouterAddress and homeRouterFingerprint identify the router that serves
// the home network. Another network may reuse 192.168.31.0/24, but it does not
// have this host key, so the local API stays off there as well.
const (
	homeRouterAddress     = "192.168.31.1:22222"
	homeRouterFingerprint = "SHA256:OmbW61ch2gJBrSVyCbT+reQTYHGoU2AJH6U9Rd6/gQE"
	homeRouterTimeout     = 3 * time.Second
)

var errHomeHostKeyRead = E.New("home router host key read")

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
	NetworkLoopback   = "this device"
	NetworkCloudflare = "Cloudflare"
	NetworkTailscale  = "Tailscale"
)

type PublishError struct {
	Local      error
	Loopback   error
	Cloudflare error
	Tailscale  error
}

func (e *PublishError) Error() string {
	return E.Errors(e.Cloudflare, e.Tailscale, e.Loopback, e.Local).Error()
}

func (e *PublishError) Unwrap() []error {
	return []error{e.Cloudflare, e.Tailscale, e.Loopback, e.Local}
}

type Publication struct {
	LocalNetwork      bool
	Loopback          bool
	Port              int
	LocalNetworkToken string
	Cloudflare        *cloudflare.Tunnel
	CloudflarePath    string
	CloudflareToken   string
	Tailscale         *tailscale.Node
	TailscaleToken    string
}

func (p *Publication) Empty() bool {
	return p == nil || !p.LocalNetwork && !p.Loopback && p.Cloudflare == nil && p.Tailscale == nil
}

type published struct {
	access             sync.Mutex
	local              net.Listener
	localPort          int
	localCredential    *Credential
	loopback           net.Listener
	loopbackPort       int
	loopbackCredential *Credential
	cloudflare         *cloudflare.Tunnel
	tunnel             net.Listener
	tunnelPath         string
	tunnelCredential   *Credential
	tailnetNode        *tailscale.Node
	tailnet            net.Listener
	tailnetCredential  *Credential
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

func (s *Server) Publish(publication *Publication) error {
	state := &s.published
	state.access.Lock()
	defer state.access.Unlock()
	if publication.Empty() {
		closeListener(state.local)
		closeListener(state.loopback)
		closeListener(state.tunnel)
		closeListener(state.tailnet)
		state.local, state.localPort, state.localCredential = nil, 0, nil
		state.loopback, state.loopbackPort, state.loopbackCredential = nil, 0, nil
		state.cloudflare, state.tunnel, state.tunnelPath = nil, nil, ""
		state.tailnetNode, state.tailnet, state.tailnetCredential = nil, nil, nil
		return nil
	}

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

	var localErr error
	authenticates := publication.LocalNetworkToken != ""
	if !publication.LocalNetwork || state.localPort != publication.Port || (state.localCredential != nil) != authenticates {
		closeListener(state.local)
		state.local, state.localPort, state.localCredential = nil, 0, nil
	}
	if publication.LocalNetwork {
		if state.local == nil {
			host := homeIPv4()
			if host == nil {
				s.options.Logger.Info("api: not on the home network, the local API stays off")
			} else if !isHomeRouter() {
				s.options.Logger.Info("api: the home router did not answer, the local API stays off")
			} else {
				listener, err := net.Listen("tcp", net.JoinHostPort(host.String(), strconv.Itoa(publication.Port)))
				if err != nil {
					localErr = E.Cause(err, "api: listen on port ", publication.Port)
				} else {
					state.local, state.localPort = listener, publication.Port
					if authenticates {
						state.localCredential = s.NewCredential(publication.LocalNetworkToken)
					}
					go s.servePublished(listener, "", state.localCredential, NetworkLocal)
				}
			}
		} else if state.localCredential != nil {
			state.localCredential.SetToken(publication.LocalNetworkToken)
		}
	}

	// The loopback publication is reachable from this device only, so it does
	// not depend on the trusted home network. The token still applies.
	var loopbackErr error
	if !publication.Loopback {
		closeListener(state.loopback)
		state.loopback, state.loopbackPort, state.loopbackCredential = nil, 0, nil
	} else if state.loopback != nil && state.loopbackPort == publication.Port && (state.loopbackCredential != nil) == authenticates {
		if state.loopbackCredential != nil {
			state.loopbackCredential.SetToken(publication.LocalNetworkToken)
		}
	} else {
		closeListener(state.loopback)
		state.loopback, state.loopbackPort, state.loopbackCredential = nil, 0, nil
		listener, err := net.Listen("tcp", net.JoinHostPort(loopbackHost, strconv.Itoa(publication.Port)))
		if err != nil {
			loopbackErr = E.Cause(err, "api: listen on the loopback port ", publication.Port)
		} else {
			state.loopback, state.loopbackPort = listener, publication.Port
			if authenticates {
				state.loopbackCredential = s.NewCredential(publication.LocalNetworkToken)
			}
			s.options.Logger.Info("api: the API is open on ", listener.Addr(), " for this device only")
			go s.servePublished(listener, "", state.loopbackCredential, NetworkLoopback)
		}
	}

	if cloudflareErr == nil && tailscaleErr == nil && localErr == nil && loopbackErr == nil {
		return nil
	}
	return &PublishError{Local: localErr, Loopback: loopbackErr, Cloudflare: cloudflareErr, Tailscale: tailscaleErr}
}

func closeListener(listener net.Listener) {
	if listener != nil {
		_ = listener.Close()
	}
}
