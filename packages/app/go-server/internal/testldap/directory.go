package testldap

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	ber "github.com/go-asn1-ber/asn1-ber"
	"github.com/go-ldap/ldap/v3"
	"github.com/youmark/pkcs8"
)

const Base = "ou=staff,dc=example,dc=test"
const DN = "uid=alice," + Base
const UUID = "f81d4fae-7dec-11d0-a765-00a0c91e6bf6"
const BindDN = "cn=reader,dc=example,dc=test"
const BindPassword = "fixture-service-password"
const UserPassword = "fixture-user-password"
const Group = "cn=reviewers,ou=groups,dc=example,dc=test"

const KeyPassphrase = "fixture-encrypted-key-passphrase"

func Start(t *testing.T, startTLS, mutual bool) (endpoint, ca, clientCert, clientKey string) {
	t.Helper()
	keyPublic, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	certificate := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, certificate, certificate, keyPublic, key)
	if err != nil {
		t.Fatal(err)
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	if mutual {
		root, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		tlsCfg.ClientAuth = tls.RequireAndVerifyClientCert
		tlsCfg.ClientCAs = x509.NewCertPool()
		tlsCfg.ClientCAs.AddCert(root)
		clientPublic, clientPrivate, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		client := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
		clientDER, err := x509.CreateCertificate(rand.Reader, client, root, clientPublic, key)
		if err != nil {
			t.Fatal(err)
		}
		clientCert = filepath.Join(t.TempDir(), "client-cert.pem")
		if err := os.WriteFile(clientCert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: clientDER}), 0o600); err != nil {
			t.Fatal(err)
		}
		clientKey = filepath.Join(t.TempDir(), "client-key.pem")
		keyDER, err := pkcs8.MarshalPrivateKey(clientPrivate, []byte(KeyPassphrase), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(clientKey, pem.EncodeToMemory(&pem.Block{Type: "ENCRYPTED PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		var active sync.WaitGroup
		defer active.Wait()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			active.Go(func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
				if !startTLS {
					conn = tls.Server(conn, tlsCfg)
				}
				serveDirectory(conn, tlsCfg, !startTLS)
			})
		}
	}()
	t.Cleanup(func() { _ = listener.Close(); <-finished })
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	scheme := "ldaps"
	if startTLS {
		scheme = "ldap"
	}
	return scheme + "://" + listener.Addr().String(), caPath, clientCert, clientKey
}

func serveDirectory(conn net.Conn, tlsConfig *tls.Config, secure bool) {
	bound := ""
	for {
		message, err := ber.ReadPacket(conn)
		if err != nil {
			return
		}
		id, operation := message.Children[0], message.Children[1]
		switch operation.Tag {
		case ldap.ApplicationExtendedRequest:
			if secure || !writeResult(conn, id, ldap.ApplicationExtendedResponse, ldap.LDAPResultSuccess) {
				return
			}
			conn = tls.Server(conn, tlsConfig)
			secure = true
		case ldap.ApplicationBindRequest:
			if !secure {
				return
			}
			dn := operation.Children[1].Value.(string)
			password := operation.Children[2].Data.String()
			code := ldap.LDAPResultInvalidCredentials
			if dn == BindDN && password == BindPassword || dn == DN && password == UserPassword || dn == "" && password == "" {
				bound, code = dn, ldap.LDAPResultSuccess
			} else {
				bound = ""
			}
			if !writeResult(conn, id, ldap.ApplicationBindResponse, code) {
				return
			}
		case ldap.ApplicationSearchRequest:
			if !secure || bound != BindDN && bound != DN {
				return
			}
			base := operation.Children[0].Value.(string)
			scope := operation.Children[1].Value.(int64)
			filter, err := ldap.DecompileFilter(operation.Children[6])
			if err != nil {
				return
			}
			var written = true
			switch {
			case base == Base && scope == 0:
				written = writeEntry(conn, id, base, nil)
			case base == DN && scope == 0 || base == Base && scope != 0 && filter == "(&(objectClass=inetOrgPerson)(uid=alice))":
				written = writeEntry(conn, id, DN, map[string]string{"ENTRYUUID": UUID, "uid": "alice", "mail": "Alice@Example.test", "cn": "Alice Example", "memberOf": Group})
			case filter == "(&(objectClass=groupOfNames)(member="+DN+"))":
				written = writeEntry(conn, id, Group, nil)
			}
			if !written || !writeResult(conn, id, ldap.ApplicationSearchResultDone, ldap.LDAPResultSuccess) {
				return
			}
		case ldap.ApplicationUnbindRequest:
			return
		default:
			return
		}
	}
}

func writeResult(conn io.Writer, id *ber.Packet, tag ber.Tag, result int) bool {
	response := ber.Encode(ber.ClassApplication, ber.TypeConstructed, tag, nil, "")
	response.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagEnumerated, result, ""))
	for range 2 {
		response.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, "", ""))
	}
	return writePacket(conn, id, response)
}

func writeEntry(conn io.Writer, id *ber.Packet, dn string, values map[string]string) bool {
	entry := ber.Encode(ber.ClassApplication, ber.TypeConstructed, ldap.ApplicationSearchResultEntry, nil, "")
	entry.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, dn, ""))
	attributes := ber.NewSequence("")
	for name, value := range values {
		attribute := ber.NewSequence("")
		attribute.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, name, ""))
		set := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSet, nil, "")
		set.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, value, ""))
		attribute.AppendChild(set)
		attributes.AppendChild(attribute)
	}
	entry.AppendChild(attributes)
	return writePacket(conn, id, entry)
}

func writePacket(conn io.Writer, id, response *ber.Packet) bool {
	message := ber.NewSequence("")
	message.AppendChild(id)
	message.AppendChild(response)
	_, err := conn.Write(message.Bytes())
	return err == nil
}
