package mailtransport

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
)

const ioTimeout = 90 * time.Second

var blockedPrefixes = func() []netip.Prefix {
	var prefixes []netip.Prefix
	for _, value := range strings.Fields("0.0.0.0/8 10.0.0.0/8 100.64.0.0/10 127.0.0.0/8 169.254.0.0/16 172.16.0.0/12 192.0.0.0/24 192.0.2.0/24 192.88.99.0/24 192.168.0.0/16 198.18.0.0/15 198.51.100.0/24 203.0.113.0/24 224.0.0.0/4 240.0.0.0/4 ::/96 64:ff9b:1::/48 100::/64 2001::/23 2001:db8::/32 2002::/16 fc00::/7 fe80::/10 fec0::/10 ff00::/8") {
		prefixes = append(prefixes, netip.MustParsePrefix(value))
	}
	return prefixes
}()

var nat64 = netip.MustParsePrefix("64:ff9b::/96")

func normalizedHost(host string) string {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if address, err := netip.ParseAddr(host); err == nil {
		return address.WithZone("").String()
	}
	return host
}

func embeddedAddress(address netip.Addr) netip.Addr {
	if nat64.Contains(address) {
		bytes := address.As16()
		return netip.AddrFrom4([4]byte(bytes[12:]))
	}
	return address.Unmap()
}

func (c *Client) allowedAddress(host string, address netip.Addr) bool {
	address = address.WithZone("")
	embedded := embeddedAddress(address)
	private := false
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(address) || prefix.Contains(embedded) {
			private = true
			break
		}
	}
	if !private {
		return true
	}
	for _, value := range c.config.AllowedPrivateHosts {
		value = normalizedHost(value)
		if value == host {
			return true
		}
		if literal, err := netip.ParseAddr(value); err == nil && (literal == address || literal == embedded) {
			return true
		}
		if prefix, err := netip.ParsePrefix(value); err == nil && (prefix.Contains(address) || prefix.Contains(embedded)) {
			return true
		}
	}
	return false
}

func (c *Client) validateEndpoint(endpoint Endpoint) error {
	host := normalizedHost(endpoint.Host)
	if host == "" || strings.ContainsAny(host, "/\\@?# \r\n\t") || endpoint.Port < 1 || endpoint.Port > 65535 {
		return errors.New("invalid IMAP or SMTP endpoint")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if !c.allowedAddress(host, addr) {
			return ErrHostNotAllowed
		}
	} else if strings.ContainsAny(host, ":[]%") {
		return errors.New("invalid IMAP or SMTP endpoint host")
	}
	return nil
}

func (c *Client) dial(ctx context.Context, endpoint Endpoint, timeout time.Duration) (net.Conn, func(), error) {
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	host := normalizedHost(endpoint.Host)
	var addresses []netip.Addr
	if address, err := netip.ParseAddr(host); err == nil {
		addresses = []netip.Addr{address}
	} else {
		var err error
		addresses, err = net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			cancel()
			return nil, nil, err
		}
	}
	if len(addresses) == 0 {
		cancel()
		return nil, nil, ErrHostNotAllowed
	}
	for _, address := range addresses {
		if !c.allowedAddress(host, address) {
			cancel()
			return nil, nil, ErrHostNotAllowed
		}
	}
	var err error
	for _, address := range addresses {
		var conn net.Conn
		conn, err = c.dialTCP(ctx, "tcp", net.JoinHostPort(address.String(), strconv.Itoa(endpoint.Port)))
		if err != nil {
			continue
		}
		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		return conn, func() { stop(); cancel(); _ = conn.Close() }, nil
	}
	cancel()
	return nil, nil, err
}

func tlsOptions(endpoint Endpoint) *tls.Config {
	return &tls.Config{ServerName: normalizedHost(endpoint.Host), MinVersion: tls.VersionTLS12, InsecureSkipVerify: endpoint.RejectUnauthorized != nil && !*endpoint.RejectUnauthorized}
}

func (c *Client) openIMAP(ctx context.Context, credential Credential) (*imapclient.Client, func(), error) {
	return c.connectIMAP(ctx, credential, nil, ioTimeout)
}

func (c *Client) connectIMAP(ctx context.Context, credential Credential, handler *imapclient.UnilateralDataHandler, timeout time.Duration) (*imapclient.Client, func(), error) {
	endpoint := c.config.IMAP
	conn, stop, err := c.dial(ctx, endpoint, timeout)
	if err != nil {
		return nil, nil, protocolError(ctx, "IMAP", err)
	}
	options := &imapclient.Options{TLSConfig: tlsOptions(endpoint), UnilateralDataHandler: handler}
	var client *imapclient.Client
	switch {
	case endpoint.Secure:
		client = imapclient.New(tls.Client(conn, options.TLSConfig), options)
	case !c.config.AllowPlaintext:
		client, err = imapclient.NewStartTLS(conn, options)
	default:
		client = imapclient.New(conn, options)
	}
	if err == nil {
		err = client.WaitGreeting()
	}
	if err != nil {
		stop()
		return nil, nil, protocolError(ctx, "IMAP", err)
	}
	if err := client.Login(credential.Username, credential.Password).Wait(); err != nil {
		stop()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, ErrCredentials
	}
	return client, stop, nil
}

func (c *Client) openSMTP(ctx context.Context, credential Credential) (*smtp.Client, func(), error) {
	endpoint := c.config.SMTP
	conn, stop, err := c.dial(ctx, endpoint, ioTimeout)
	if err != nil {
		return nil, nil, protocolError(ctx, "SMTP", err)
	}
	var client *smtp.Client
	switch {
	case endpoint.Secure:
		client = smtp.NewClient(tls.Client(conn, tlsOptions(endpoint)))
	case !c.config.AllowPlaintext:
		client, err = smtp.NewClientStartTLS(conn, tlsOptions(endpoint))
	default:
		client = smtp.NewClient(conn)
	}
	if err != nil {
		stop()
		return nil, nil, protocolError(ctx, "SMTP", err)
	}
	var auth sasl.Client
	if client.SupportsAuth("PLAIN") {
		auth = sasl.NewPlainClient("", credential.Username, credential.Password)
	} else if client.SupportsAuth("LOGIN") {
		auth = sasl.NewLoginClient(credential.Username, credential.Password)
	}
	if auth == nil || client.Auth(auth) != nil {
		stop()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, ErrCredentials
	}
	return client, stop, nil
}
