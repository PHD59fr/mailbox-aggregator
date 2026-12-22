package mailproxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/netip"
	stdsmtp "net/smtp"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/emersion/go-sasl"
	gosmtp "github.com/emersion/go-smtp"
	"github.com/example/mail-aggregator/internal/config"
	"github.com/example/mail-aggregator/internal/filestore"
	"github.com/example/mail-aggregator/internal/operations"
	"github.com/example/mail-aggregator/internal/outbound"
	"github.com/example/mail-aggregator/internal/user"
	"github.com/google/uuid"
)

const testPassword = "dedicated-client-password-123456"

func proxyFixture(t *testing.T) (*Service, uuid.UUID, *tls.Config) {
	t.Helper()
	dir := t.TempDir()
	store, err := filestore.New(filepath.Join(dir, "data"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	index, err := filestore.OpenUserIndex(store.IndexDirectory())
	if err != nil {
		t.Fatal(err)
	}
	ops := operations.NewRegistry()
	users := user.NewService(store, index, nil, ops)
	id, err := users.Register("alice@example.test", user.RegistrationFiles{AuthJSON: []byte(`{}`), Accounts: []byte(`{}`), SMTP: []byte(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"proxy.example.test"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPath, keyPath := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err = os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0600); err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	cfg := config.Config{IMAPProxyEnabled: true, SMTPProxyEnabled: true, IMAPProxyAddress: "127.0.0.1:0", SMTPProxyAddress: "127.0.0.1:0", MailProxyHostname: "proxy.example.test", MailProxyCertFile: certPath, MailProxyKeyFile: keyPath}
	s := New(cfg, store, index, users, outbound.Policy{AllowedPorts: make(map[uint16]struct{}), AllowedCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}}, ops, nil)
	s.RootCAs = roots
	t.Cleanup(func() { s.Close(); ops.Close() })
	return s, id, &tls.Config{MinVersion: tls.VersionTLS12, ServerName: "proxy.example.test", RootCAs: roots, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
}

func imapProvider(t *testing.T, s *Service, tlsConfig *tls.Config, security, subject string) Target {
	t.Helper()
	target, _, _ := startIMAPProvider(t, s, tlsConfig, security, subject)
	return target
}

func startIMAPProvider(t *testing.T, s *Service, tlsConfig *tls.Config, security, subject string) (Target, *imapmemserver.User, func()) {
	t.Helper()
	memory := imapmemserver.New()
	u := imapmemserver.NewUser("provider-user", "provider-imap-secret")
	if err := u.Create("INBOX", nil); err != nil {
		t.Fatal(err)
	}
	message := "From: sender@example.test\r\nTo: recipient@example.test\r\nSubject: " + subject + "\r\n\r\nHello through the proxy\r\n"
	if _, err := u.Append("INBOX", strings.NewReader(message), &imap.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	memory.AddUser(u)
	server := imapserver.New(&imapserver.Options{NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
		return memory.NewSession(), nil, nil
	}, TLSConfig: tlsConfig, Caps: imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapIdle: {}}})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := uint16(listener.Addr().(*net.TCPAddr).Port)
	s.Policy.AllowedPorts[port] = struct{}{}
	var served net.Listener = listener
	if security == "tls" {
		served = tls.NewListener(listener, tlsConfig)
	}
	go func() { _ = server.Serve(served) }()
	stop := sync.OnceFunc(func() { _ = server.Close(); _ = served.Close() })
	t.Cleanup(stop)
	return Target{ID: "inbox", Host: "127.0.0.1", Port: port, Security: security, Username: "provider-user", Password: "provider-imap-secret"}, u, stop
}

func smtpProvider(t *testing.T, s *Service, tlsConfig *tls.Config, security string, mechanisms ...string) (Target, <-chan string) {
	t.Helper()
	mechanism := "PLAIN"
	if len(mechanisms) > 0 {
		mechanism = mechanisms[0]
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := uint16(listener.Addr().(*net.TCPAddr).Port)
	s.Policy.AllowedPorts[port] = struct{}{}
	messages := make(chan string, 8)
	var mu sync.Mutex
	connections := make(map[net.Conn]struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			raw, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			connections[raw] = struct{}{}
			mu.Unlock()
			go func() {
				defer raw.Close()
				defer func() { mu.Lock(); delete(connections, raw); mu.Unlock() }()
				_ = raw.SetDeadline(time.Now().Add(10 * time.Second))
				var conn net.Conn = raw
				secure := security == "tls"
				if secure {
					conn = tls.Server(raw, tlsConfig)
				}
				p := textproto.NewConn(conn)
				_ = p.PrintfLine("220 test ESMTP")
				authed := false
				for {
					command, err := p.ReadLine()
					if err != nil {
						return
					}
					switch {
					case strings.HasPrefix(command, "EHLO"):
						if secure {
							_ = p.PrintfLine("250-provider\r\n250 AUTH %s", mechanism)
						} else {
							_ = p.PrintfLine("250-provider\r\n250 STARTTLS")
						}
					case command == "STARTTLS":
						_ = p.PrintfLine("220 Begin TLS")
						conn = tls.Server(raw, tlsConfig)
						p = textproto.NewConn(conn)
						secure = true
					case strings.HasPrefix(command, "AUTH PLAIN "):
						data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(command, "AUTH PLAIN "))
						authed = secure && err == nil && string(data) == "\x00provider-user\x00provider-smtp-secret"
						if authed {
							_ = p.PrintfLine("235 authenticated")
						} else {
							_ = p.PrintfLine("535 rejected")
						}
					case mechanism == "LOGIN" && strings.HasPrefix(command, "AUTH LOGIN "):
						username := strings.TrimPrefix(command, "AUTH LOGIN ")
						_ = p.PrintfLine("334 UGFzc3dvcmQ6")
						password, _ := p.ReadLine()
						authed = secure && username == base64.StdEncoding.EncodeToString([]byte("provider-user")) && password == base64.StdEncoding.EncodeToString([]byte("provider-smtp-secret"))
						if authed {
							_ = p.PrintfLine("235 authenticated")
						} else {
							_ = p.PrintfLine("535 rejected")
						}
					case command == "QUIT":
						_ = p.PrintfLine("221 Bye")
						return
					case !authed:
						_ = p.PrintfLine("530 Authenticate first")
					case strings.HasPrefix(command, "RCPT TO:<later@"):
						_ = p.PrintfLine("450 4.2.0 greylisted")
					case strings.HasPrefix(command, "RCPT TO:<gone@"):
						_ = p.PrintfLine("550 5.1.1 unknown user")
					case strings.HasPrefix(command, "MAIL FROM:"), strings.HasPrefix(command, "RCPT TO:"), command == "RSET", command == "NOOP":
						_ = p.PrintfLine("250 Accepted")
					case command == "DATA":
						_ = p.PrintfLine("354 Data")
						data, err := p.ReadDotBytes()
						if err != nil {
							return
						}
						switch {
						case strings.Contains(string(data), "reject-permanently"):
							_ = p.PrintfLine("550 5.7.1 rejected")
						case strings.Contains(string(data), "reject-temporarily"):
							_ = p.PrintfLine("451 4.3.0 try later")
						default:
							messages <- string(data)
							_ = p.PrintfLine("250 queued")
						}
					default:
						_ = p.PrintfLine("500 Unknown")
					}
				}
			}()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
		mu.Lock()
		for conn := range connections {
			_ = conn.Close()
		}
		mu.Unlock()
	})
	return Target{ID: "sender", Host: "127.0.0.1", Port: port, Security: security, Username: "provider-user", Password: "provider-smtp-secret", SenderEmail: "from@example.test"}, messages
}

func TestGatewaysReadAndSendWithExternalClients(t *testing.T) {
	for _, security := range []string{"tls", "starttls"} {
		t.Run(security, func(t *testing.T) {
			s, id, options := proxyFixture(t)
			var logs logBuffer
			s.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			imapTarget := imapProvider(t, s, options, security, "Proxy reader")
			smtpTarget, messages := smtpProvider(t, s, options, security)
			if _, err := s.Save(id, testPassword, Targets{IMAP: &imapTarget, SMTP: &smtpTarget}, "*"); err != nil {
				t.Fatal(err)
			}
			if err := s.Start(); err != nil {
				t.Fatal(err)
			}
			// Real IMAP client over TLS, then CAPABILITY, SELECT and FETCH.
			client, err := imapclient.DialTLS(s.listeners[0].Addr().String(), &imapclient.Options{TLSConfig: options})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			if err = client.Authenticate(sasl.NewPlainClient("", "alice@example.test", testPassword)); err != nil {
				t.Fatal(err)
			}
			caps, err := client.Capability().Wait()
			if err != nil || !caps.Has(imap.CapIdle) {
				t.Fatalf("gateway capabilities missing: %v", err)
			}
			selected, err := client.Select("INBOX", nil).Wait()
			if err != nil || selected.NumMessages != 1 {
				t.Fatalf("upstream inbox unavailable: %v", err)
			}
			fetched, err := client.Fetch(imap.SeqSetNum(1), &imap.FetchOptions{Envelope: true, BodySection: []*imap.FetchItemBodySection{{Peek: true}}}).Collect()
			if err != nil || len(fetched) != 1 || fetched[0].Envelope.Subject != "Proxy reader" {
				t.Fatalf("message not relayed: %v", err)
			}
			// A separate SMTP login on the same IP must not be throttled after success.
			conn, err := tls.Dial("tcp", s.listeners[1].Addr().String(), options)
			if err != nil {
				t.Fatal(err)
			}
			smtpClient, err := stdsmtp.NewClient(conn, "proxy.example.test")
			if err != nil {
				t.Fatal(err)
			}
			defer smtpClient.Close()
			if err = smtpClient.Auth(stdsmtp.PlainAuth("", "alice@example.test", testPassword, "proxy.example.test")); err != nil {
				t.Fatal(err)
			}
			if err = smtpClient.Mail("from@example.test"); err != nil {
				t.Fatal(err)
			}
			if err = smtpClient.Rcpt("to@example.test"); err != nil {
				t.Fatal(err)
			}
			writer, err := smtpClient.Data()
			if err != nil {
				t.Fatal(err)
			}
			_, err = io.WriteString(writer, "From: from@example.test\r\nTo: to@example.test\r\nSubject: Client proxy\r\n\r\nSynthetic message\r\n")
			if err != nil {
				t.Fatal(err)
			}
			if err = writer.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case body := <-messages:
				if !strings.Contains(body, "Synthetic message") {
					t.Fatal("body missing")
				}
			case <-time.After(time.Second):
				t.Fatal("message not received")
			}
			if err = smtpClient.Quit(); err != nil {
				t.Fatal(err)
			}
			if err = client.Logout().Wait(); err != nil {
				t.Fatal(err)
			}
			s.Close()
			for _, secret := range []string{testPassword, "alice@example.test", "provider-user", "provider-imap-secret", "provider-smtp-secret", "from@example.test", "to@example.test", "Proxy reader", "Synthetic message"} {
				if strings.Contains(logs.String(), secret) {
					t.Fatalf("gateway logs leaked private data: %s", logs.String())
				}
			}
			for _, field := range []string{`"protocol":"imap"`, `"protocol":"smtp"`, `"component":"gateway"`, `"component":"gateway_upstream"`, `"operation":"authenticate"`, `"operation":"send"`, `"status":"closed"`} {
				if !strings.Contains(logs.String(), field) {
					t.Fatalf("gateway log missing %s: %s", field, logs.String())
				}
			}
		})
	}
}

func TestProxyEncryptionIsolationRotationAndVaultChanges(t *testing.T) {
	s, id, _ := proxyFixture(t)
	target := Target{ID: "sender", Host: "smtp.example.test", Port: 465, Security: "tls", Username: "secret-user", Password: "provider-password", SenderEmail: "from@example.test"}
	revision, err := s.Save(id, testPassword, Targets{SMTP: &target}, "*")
	if err != nil {
		t.Fatal(err)
	}
	data, _, err := s.Store.ReadUserFile(id, "proxy.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{testPassword, target.Password, target.Username, target.Host} {
		if bytes.Contains(data, []byte(secret)) {
			t.Fatal("plaintext proxy secret persisted")
		}
	}
	info, err := os.Stat(filepath.Join(s.Store.Root(), "users", id.String(), "proxy.json"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("unsafe file permissions")
	}
	if _, _, _, err = s.unlock("alice@example.test", "wrong", "smtp"); err == nil {
		t.Fatal("wrong password accepted")
	}
	if _, _, _, err = s.unlock("missing@example.test", testPassword, "smtp"); err == nil {
		t.Fatal("missing user accepted")
	}
	if _, _, _, err = s.unlock("alice@example.test", testPassword, "imap"); err == nil {
		t.Fatal("unconfigured protocol accepted")
	}
	other, err := s.Users.Register("bob@example.test", user.RegistrationFiles{Accounts: []byte(`{}`), SMTP: []byte(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Store.WriteUserFile(other, "proxy.json", data, "*"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = s.unlock("bob@example.test", testPassword, "smtp"); err == nil {
		t.Fatal("encrypted record was transferable between users")
	}
	if _, err = s.Save(id, "new-password-for-client-123", Targets{SMTP: &target}, "*"); err == nil {
		t.Fatal("stale revision overwrote proxy")
	}
	revision, err = s.Save(id, "new-password-for-client-123", Targets{SMTP: &target}, revision)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = s.unlock("alice@example.test", testPassword, "smtp"); err == nil {
		t.Fatal("old password survived rotation")
	}
	if _, _, _, err = s.unlock("alice@example.test", "new-password-for-client-123", "smtp"); err != nil {
		t.Fatal(err)
	}
	_, smtpRevision, err := s.Store.ReadUserFile(id, "smtp.enc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Store.WriteUserFile(id, "smtp.enc", []byte(`{"changed":true}`), smtpRevision); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = s.unlock("alice@example.test", "new-password-for-client-123", "smtp"); err == nil {
		t.Fatal("obsolete provider secret survived vault modification")
	}
	status, _, err := s.Status(id)
	if err != nil || !status.Stale {
		t.Fatal("outdated proxy not reported")
	}
	if _, err = s.Save(id, "", Targets{}, revision); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = s.unlock("alice@example.test", "new-password-for-client-123", "smtp"); err == nil {
		t.Fatal("disabled proxy authenticated")
	}
}

func TestIMAPRoutesSelectedMailboxesAndKeepsTheOriginalLogin(t *testing.T) {
	s, id, options := proxyFixture(t)
	work, workUser, _ := startIMAPProvider(t, s, options, "tls", "Work message")
	personal, personalUser, stopPersonal := startIMAPProvider(t, s, options, "starttls", "Personal message")
	work.ID, personal.ID = "work", "personal"

	revision, err := s.Save(id, testPassword, Targets{IMAP: &work}, "*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Save(id, testPassword, Targets{Mailboxes: []Target{work, work}}, revision); err == nil {
		t.Fatal("duplicate mailboxes were accepted")
	}
	revision, err = s.Save(id, testPassword, Targets{Mailboxes: []Target{work, personal}}, revision)
	if err != nil {
		t.Fatal(err)
	}
	if status, _, err := s.Status(id); err != nil || status.IMAPID != "work" || !slices.Equal(status.IMAPIDs, []string{"work", "personal"}) {
		t.Fatalf("unexpected mailbox status: %+v, %v", status, err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	address := s.listeners[0].Addr().String()
	client, err := imapclient.DialTLS(address, &imapclient.Options{TLSConfig: options})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.Authenticate(sasl.NewPlainClient("", "alice@example.test", testPassword)); err != nil {
		t.Fatal(err)
	}
	personalInbox := imapRouteName(personal) + "/INBOX"
	folders, err := client.List("", "*", nil).Collect()
	if err != nil || !slices.ContainsFunc(folders, func(folder *imap.ListData) bool { return folder.Mailbox == personalInbox }) {
		t.Fatalf("personal inbox not listed: %v", err)
	}
	for _, name := range []string{"Subscribed & café", "Unsubscribed"} {
		if err := workUser.Create(name, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := workUser.Subscribe("Subscribed & café"); err != nil {
		t.Fatal(err)
	}
	subscribed, err := client.List("", imapRouteName(work)+"/*", &imap.ListOptions{SelectSubscribed: true}).Collect()
	if err != nil || len(subscribed) != 1 || subscribed[0].Mailbox != imapRouteName(work)+"/Subscribed & café" {
		t.Fatalf("legacy subscriptions: %v, %v", subscribed, err)
	}
	for _, route := range []struct{ folder, subject string }{
		{"INBOX", "Work message"},
		{personalInbox, "Personal message"},
	} {
		selected, err := client.Select(route.folder, nil).Wait()
		if err != nil {
			t.Fatal(err)
		}
		status, err := client.Status(route.folder, &imap.StatusOptions{UIDValidity: true}).Wait()
		if err != nil || status.UIDValidity != selected.UIDValidity {
			t.Fatalf("inconsistent UIDVALIDITY for %q: %v", route.folder, err)
		}
		messages, err := client.Fetch(imap.SeqSetNum(1), &imap.FetchOptions{Envelope: true, BodySection: []*imap.FetchItemBodySection{{Peek: true}}}).Collect()
		if err != nil || len(messages) != 1 || messages[0].Envelope.Subject != route.subject || !bytes.Contains(messages[0].BodySection[0].Bytes, []byte("Hello through the proxy")) {
			t.Fatalf("wrong mailbox: %v", err)
		}
		matches, err := client.Search(&imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Subject", Value: route.subject}}}, nil).Wait()
		if err != nil || !slices.Equal(matches.AllSeqNums(), []uint32{1}) {
			t.Fatalf("search did not query %q: %v", route.folder, err)
		}
	}
	if _, err := client.Copy(imap.SeqSetNum(1), "INBOX").Wait(); err == nil {
		t.Fatal("cross-provider COPY was accepted")
	}
	personalArchive := imapRouteName(personal) + "/Archives/2026"
	if err := client.Create(personalArchive, nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Copy(imap.SeqSetNum(1), personalArchive).Wait(); err != nil {
		t.Fatal(err)
	}
	data, err := client.Select(personalArchive, nil).Wait()
	if err != nil || data.NumMessages != 1 {
		t.Fatalf("copy did not reach the selected provider: %v", err)
	}
	if _, err := client.Select(personalInbox, nil).Wait(); err != nil {
		t.Fatal(err)
	}
	idle, err := client.Idle()
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	// The provider can enter IDLE after the gateway acknowledges the client.
	for client.Mailbox().NumMessages == 1 && time.Now().Before(deadline) {
		if _, err := personalUser.Append("INBOX", strings.NewReader("Subject: New mail\r\n\r\nIDLE check\r\n"), &imap.AppendOptions{}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if client.Mailbox().NumMessages <= 1 {
		t.Fatal("mail arriving at the selected provider did not reach the idling client")
	}
	if err := idle.Close(); err != nil {
		t.Fatal(err)
	}
	if err := idle.Wait(); err != nil {
		t.Fatal(err)
	}
	workInbox := imapRouteName(work) + "/INBOX"
	initial, err := client.Select(workInbox, nil).Wait()
	if err != nil {
		t.Fatal(err)
	}
	stopPersonal()
	if _, err := client.List("", "*", nil).Collect(); err == nil {
		t.Fatal("an incomplete listing reported success")
	}
	folders, err = client.List(imapRouteName(work), "%", nil).Collect()
	if err != nil || !slices.ContainsFunc(folders, func(folder *imap.ListData) bool { return folder.Mailbox == workInbox }) {
		t.Fatalf("healthy account could not list its folders: %v", err)
	}
	folders, err = client.List("", workInbox, nil).Collect()
	if err != nil || len(folders) != 1 || folders[0].Mailbox != workInbox {
		t.Fatalf("healthy account could not list its exact inbox: %v", err)
	}
	if _, err := client.Select(workInbox, nil).Wait(); err != nil {
		t.Fatalf("healthy account could not open its inbox: %v", err)
	}
	revision, err = s.SaveAccess(id, testPassword, Targets{Mailboxes: []Target{work}}, revision, false, "")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-client.Closed():
	case <-time.After(time.Second):
		t.Fatal("changing the selected mailboxes left the old session connected")
	}
	if _, target, _, err := s.unlock("alice@example.test", testPassword, "imap"); err != nil || len(target.routes) != 1 || target.ID != work.ID {
		t.Fatal("the unchanged login and password did not pick up the new permissions")
	}
	single, err := imapclient.DialTLS(address, &imapclient.Options{TLSConfig: options})
	if err != nil {
		t.Fatal(err)
	}
	defer single.Close()
	if err := single.Login("alice@example.test", testPassword).Wait(); err != nil {
		t.Fatal(err)
	}
	folders, err = single.List("", "*", nil).Collect()
	if err != nil || !slices.ContainsFunc(folders, func(folder *imap.ListData) bool { return folder.Mailbox == workInbox }) ||
		slices.ContainsFunc(folders, func(folder *imap.ListData) bool { return strings.HasPrefix(folder.Mailbox, imapRouteName(personal)) }) {
		t.Fatalf("folder paths changed after removing an account: %v", err)
	}
	after, err := single.Select(workInbox, nil).Wait()
	if err != nil || initial.UIDValidity != after.UIDValidity {
		t.Fatalf("UIDVALIDITY changed after removing an account: %v", err)
	}
	legacy, err := imapclient.DialTLS(address, &imapclient.Options{TLSConfig: options})
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	if err := legacy.Login("alice@example.test/personal", testPassword).Wait(); err == nil {
		t.Fatal("mailbox-suffixed login still authenticated")
	}
}

func TestIMAPListReturnsHealthyFoldersWhileAnotherProviderWaits(t *testing.T) {
	s, id, tlsConfig := proxyFixture(t)
	healthy := imapProvider(t, s, tlsConfig, "tls", "Healthy")
	stalled, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer stalled.Close()
	slow := healthy
	slow.ID, slow.Port = "slow", uint16(stalled.Addr().(*net.TCPAddr).Port)
	s.Policy.AllowedPorts[slow.Port] = struct{}{}
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := stalled.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	if _, err := s.Save(id, testPassword, Targets{Mailboxes: []Target{slow, healthy}}, "*"); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	client, err := imapclient.DialTLS(s.listeners[0].Addr().String(), &imapclient.Options{TLSConfig: tlsConfig})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.Login("alice@example.test", testPassword).Wait(); err != nil {
		t.Fatal(err)
	}

	list := client.List("", "*", nil)
	found := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		for folder := list.Next(); folder != nil; folder = list.Next() {
			if folder.Mailbox == imapRouteName(healthy)+"/INBOX" {
				close(found)
			}
		}
		done <- list.Close()
	}()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case conn := <-accepted:
		defer conn.Close()
		select {
		case <-found:
		case <-timer.C:
			t.Fatal("healthy folders were blocked by the first provider")
		}
		_ = conn.Close()
	case <-timer.C:
		t.Fatal("the slow provider was not contacted")
	}
	if err := <-done; err == nil {
		t.Fatal("incomplete listing reported success")
	}
}

func TestSaveAccessPreservesDisabledProtocol(t *testing.T) {
	s, id, tlsConfig := proxyFixture(t)
	first := imapProvider(t, s, tlsConfig, "tls", "First")
	second := first
	second.ID = "second"
	sender := Target{ID: "sender", Host: "smtp.example.test", Port: 465, Security: "tls", Username: "user", Password: "secret", SenderEmail: "first@example.test"}
	revision, err := s.SaveAccess(id, testPassword, Targets{Mailboxes: []Target{first, second}, Senders: []Target{sender}}, "*", false, "")
	if err != nil {
		t.Fatal(err)
	}
	s.Config.IMAPProxyEnabled = false
	sender.SenderEmail = "second@example.test"
	changed := Targets{Senders: []Target{sender}}
	revision, err = s.SaveAccess(id, testPassword, changed, revision, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, got, _, err := s.unlock("alice@example.test", testPassword, "smtp"); err != nil || got.SenderEmail != sender.SenderEmail {
		t.Fatalf("SMTP update failed: %v", err)
	}

	s.Config.IMAPProxyEnabled = true
	if _, got, _, err := s.unlock("alice@example.test", testPassword, "imap"); err != nil || len(got.routes) != 2 || got.routes[0].ID != first.ID || got.routes[1].ID != second.ID {
		t.Fatalf("IMAP access did not survive SMTP update: %v", err)
	}

	s.Config.IMAPProxyEnabled = false
	const newPassword = "a-rotated-proxy-password"
	if _, err := s.SaveAccess(id, newPassword, changed, revision, true, ""); !errors.Is(err, ErrProxyPassword) {
		t.Fatalf("rotation without current password: %v", err)
	}
	if _, err := s.SaveAccess(id, newPassword, changed, revision, true, testPassword); err != nil {
		t.Fatal(err)
	}
	s.Config.IMAPProxyEnabled = true
	if _, got, _, err := s.unlock("alice@example.test", newPassword, "imap"); err != nil || len(got.routes) != 2 {
		t.Fatalf("IMAP access did not survive password rotation: %v", err)
	}
}

func TestSMTPRoutesOnlyTheAuthenticatedUsersAddresses(t *testing.T) {
	s, id, options := proxyFixture(t)
	one, messagesOne := smtpProvider(t, s, options, "tls")
	two, messagesTwo := smtpProvider(t, s, options, "starttls")
	one.ID, one.SenderEmail = "one", "alice@example.test"
	two.ID, two.SenderEmail = "two", "alias@example.test"
	if _, err := s.Save(id, testPassword, Targets{Senders: []Target{one, two}}, "*"); err != nil {
		t.Fatal(err)
	}
	if status, _, err := s.Status(id); err != nil || !slices.Equal(status.SMTPIDs, []string{"one", "two"}) {
		t.Fatalf("enabled senders did not persist: %+v, %v", status, err)
	}
	bob, err := s.Users.Register("bob@example.test", user.RegistrationFiles{Accounts: []byte(`{}`), SMTP: []byte(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	bobTarget := two
	bobTarget.ID, bobTarget.SenderEmail = "bob", "bob@example.test"
	if _, err = s.Save(bob, testPassword, Targets{SMTP: &bobTarget}, "*"); err != nil {
		t.Fatal(err)
	}
	if err = s.Start(); err != nil {
		t.Fatal(err)
	}
	client, err := gosmtp.DialTLS(s.listeners[1].Addr().String(), options)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err = client.Auth(sasl.NewLoginClient("alice@example.test", testPassword)); err != nil {
		t.Fatal(err)
	}
	for _, from := range []string{"outsider@example.test", bobTarget.SenderEmail} {
		if err = client.Mail(from, nil); err == nil {
			t.Fatalf("unauthorized envelope sender %s accepted", from)
		}
	}
	if err = client.SendMail(one.SenderEmail, []string{"to@example.test"}, strings.NewReader("From: bob@example.test\r\n\r\nForged author\r\n")); err == nil {
		t.Fatal("forged message author accepted")
	}
	if err = client.SendMail(one.SenderEmail, []string{"to@example.test"}, strings.NewReader("From: alice@example.test\r\nFrom: bob@example.test\r\n\r\nDuplicate author\r\n")); err == nil {
		t.Fatal("duplicate From header accepted")
	}
	select {
	case <-messagesOne:
		t.Fatal("forged author reached provider one")
	case <-messagesTwo:
		t.Fatal("forged author reached provider two")
	default:
	}
	for _, route := range []struct {
		from     string
		messages <-chan string
	}{{one.SenderEmail, messagesOne}, {two.SenderEmail, messagesTwo}} {
		body := "From: " + route.from + "\r\nTo: to@example.test\r\nSubject: Routed\r\n\r\nSynthetic routed message\r\n"
		if err = client.SendMail(route.from, []string{"to@example.test"}, strings.NewReader(body)); err != nil {
			t.Fatal(err)
		}
		select {
		case message := <-route.messages:
			if !strings.Contains(message, route.from) {
				t.Fatal("wrong route")
			}
		case <-time.After(time.Second):
			t.Fatal("message routed to wrong provider")
		}
	}
	bobClient, err := gosmtp.DialTLS(s.listeners[1].Addr().String(), options)
	if err != nil {
		t.Fatal(err)
	}
	defer bobClient.Close()
	if err = bobClient.Auth(sasl.NewPlainClient("", "bob@example.test", testPassword)); err != nil {
		t.Fatal(err)
	}
	if err = bobClient.Mail(one.SenderEmail, nil); err == nil {
		t.Fatal("bob used alice's sender")
	}
	if err = bobClient.SendMail(bobTarget.SenderEmail, []string{"to@example.test"}, strings.NewReader("From: bob@example.test\r\n\r\nBob's synthetic message\r\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-messagesTwo:
	case <-time.After(time.Second):
		t.Fatal("bob's own sender unavailable")
	}
}

func TestSMTPRejectsAmbiguousAndUnownedAuthorHeaders(t *testing.T) {
	for _, headers := range []string{"From: other@example.test", "From: owner@example.test\r\nSender: other@example.test", "From: owner@example.test\r\nResent-From: other@example.test", "From: owner@example.test\r\nFrom: owner@example.test", "From: owner@example.test, other@example.test", "Subject: missing author"} {
		if validAuthor([]byte(headers+"\r\n\r\nBody"), "owner@example.test") {
			t.Fatal("unauthorized author headers accepted")
		}
	}
	if !validAuthor([]byte("From: Owner <owner@example.test>\r\n\r\nBody"), "owner@example.test") {
		t.Fatal("display-name author rejected")
	}
}

func TestSMTPRevocationInterruptsAnOpenSubmission(t *testing.T) {
	s, id, options := proxyFixture(t)
	target, messages := smtpProvider(t, s, options, "tls")
	revision, err := s.Save(id, testPassword, Targets{SMTP: &target}, "*")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Start(); err != nil {
		t.Fatal(err)
	}
	client, err := gosmtp.DialTLS(s.listeners[1].Addr().String(), options)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err = client.Auth(sasl.NewPlainClient("", "alice@example.test", testPassword)); err != nil {
		t.Fatal(err)
	}
	if err = client.Mail(target.SenderEmail, nil); err != nil {
		t.Fatal(err)
	}
	if err = client.Rcpt("recipient@example.test", nil); err != nil {
		t.Fatal(err)
	}
	writer, err := client.Data()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(writer, "From: from@example.test\r\n\r\nUnfinished message")
	if _, err = s.Save(id, "", Targets{}, revision); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- writer.Close() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("revoked submission was accepted")
		}
	case <-time.After(time.Second):
		t.Fatal("revocation left SMTP submission blocked")
	}
	select {
	case <-messages:
		t.Fatal("unfinished message reached upstream")
	default:
	}
}

func TestGatewaysServeSeparatePublicHostnames(t *testing.T) {
	s, _, _ := proxyFixture(t)
	dir := t.TempDir()
	s.Config.MailProxyHostname = ""
	s.Config.IMAPProxyHostname = "imap.example.test"
	s.Config.SMTPProxyHostname = "smtp.example.test"
	s.Config.MailProxyCertFile = filepath.Join(dir, "cert.pem")
	s.Config.MailProxyKeyFile = filepath.Join(dir, "key.pem")
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	cert, err := os.ReadFile(s.Config.MailProxyCertFile)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(cert) {
		t.Fatal("generated certificate is invalid")
	}
	for i, tc := range []struct{ host, greeting string }{
		{s.Config.IMAPProxyHostname, "* OK"},
		{s.Config.SMTPProxyHostname, "220 smtp.example.test "},
	} {
		client, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", s.listeners[i].Addr().String(), &tls.Config{RootCAs: roots, ServerName: tc.host, MinVersion: tls.VersionTLS12})
		if err != nil {
			t.Fatal(err)
		}
		_ = client.SetDeadline(time.Now().Add(time.Second))
		greeting, err := bufio.NewReader(client).ReadString('\n')
		_ = client.Close()
		if err != nil || !strings.HasPrefix(greeting, tc.greeting) {
			t.Fatalf("wrong greeting for %s: %q %v", tc.host, greeting, err)
		}
	}
}

func TestGatewaysCreateAndReuseTLSOnDirectStartup(t *testing.T) {
	s, _, _ := proxyFixture(t)
	dir := t.TempDir()
	s.Config.MailProxyCertFile = filepath.Join(dir, "proxy-certs/fullchain.pem")
	s.Config.MailProxyKeyFile = filepath.Join(dir, "proxy-certs/privkey.pem")
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	cert, err := os.ReadFile(s.Config.MailProxyCertFile)
	if err != nil {
		t.Fatal(err)
	}
	key, err := os.ReadFile(s.Config.MailProxyKeyFile)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(cert) {
		t.Fatal("generated certificate is invalid")
	}
	client, err := tls.Dial("tcp", s.listeners[0].Addr().String(), &tls.Config{RootCAs: roots, ServerName: s.Config.MailProxyHostname, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	greeting, err := bufio.NewReader(client).ReadString('\n')
	_ = client.Close()
	if err != nil || !strings.HasPrefix(greeting, "* OK") {
		t.Fatal("gateway did not start with its generated certificate")
	}
	s.Close()
	again := New(s.Config, s.Store, s.Index, s.Users, s.Policy, s.Operations, nil)
	defer again.Close()
	if err = again.Start(); err != nil {
		t.Fatal(err)
	}
	certAfter, _ := os.ReadFile(s.Config.MailProxyCertFile)
	keyAfter, _ := os.ReadFile(s.Config.MailProxyKeyFile)
	if !bytes.Equal(cert, certAfter) || !bytes.Equal(key, keyAfter) {
		t.Fatal("restart changed persistent TLS identity")
	}
}

func TestProxyDisableAndAccountDeletionDisconnectClients(t *testing.T) {
	for _, action := range []string{"disable", "delete", "invalidate"} {
		t.Run(action, func(t *testing.T) {
			s, id, options := proxyFixture(t)
			target := imapProvider(t, s, options, "tls", "Proxy reader")
			revision, err := s.Save(id, testPassword, Targets{IMAP: &target}, "*")
			if err != nil {
				t.Fatal(err)
			}
			if err = s.Start(); err != nil {
				t.Fatal(err)
			}
			client, err := imapclient.DialTLS(s.listeners[0].Addr().String(), &imapclient.Options{TLSConfig: options})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			if err = client.Login("alice@example.test", testPassword).Wait(); err != nil {
				t.Fatal(err)
			}
			switch action {
			case "disable":
				_, err = s.Save(id, "", Targets{}, revision)
			case "delete":
				err = s.Users.DeleteOwn(id)
			case "invalidate":
				s.Invalidate(id)
			}
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-client.Closed():
			case <-time.After(time.Second):
				t.Fatal("revocation left client connected")
			}
		})
	}
}

func TestProxyRejectsUnauthenticatedRelayAndSharesFailedIPCooldown(t *testing.T) {
	s, id, options := proxyFixture(t)
	var logs logBuffer
	s.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	target, messages := smtpProvider(t, s, options, "tls")
	if _, err := s.Save(id, testPassword, Targets{SMTP: &target}, "*"); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	conn, err := tls.Dial("tcp", s.listeners[1].Addr().String(), options)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	p := textproto.NewConn(conn)
	if _, _, err = p.ReadResponse(220); err != nil {
		t.Fatal(err)
	}
	_ = p.PrintfLine("MAIL FROM:<forged@example.test>")
	if _, _, err = p.ReadResponse(502); err != nil {
		t.Fatal("unauthenticated relay accepted")
	}
	_ = p.PrintfLine("EHLO test")
	_, _, _ = p.ReadResponse(250)
	_ = p.PrintfLine("AUTH PLAIN %s", base64.StdEncoding.EncodeToString([]byte("\x00alice@example.test\x00wrong")))
	if _, _, err = p.ReadResponse(535); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	blockedAt := s.failures["127.0.0.1"]
	s.mu.Unlock()
	if blockedAt.IsZero() {
		t.Fatal("failure did not impose cooldown")
	}
	if !strings.Contains(logs.String(), `"operation":"authenticate"`) || !strings.Contains(logs.String(), `"status":"failed"`) || strings.Contains(logs.String(), "alice@example.test") || strings.Contains(logs.String(), testPassword) {
		t.Fatalf("unsafe or missing authentication failure log: %s", logs.String())
	}
	if _, _, _, err = s.authenticate(conn, "alice@example.test", testPassword, "imap"); err == nil {
		t.Fatal("cooldown not shared across protocols")
	}
	select {
	case <-messages:
		t.Fatal("unauthenticated message reached provider")
	default:
	}
}

func TestLoginArguments(t *testing.T) {
	for _, tc := range []struct {
		input, continuation, user, password string
		bad                                 bool
	}{
		{`user password`, "", "user", "password", false},
		{`"a b" "p\\\"word"`, "", "a b", `p\"word`, false},
		{"{4}", "user {8}\r\npassword\r\n", "user", "password", false},
		{`"user""password"`, "", "", "", true},
		{`user password extra`, "", "", "", true},
		{"{9000}", "", "", "", true},
	} {
		t.Run(fmt.Sprint(tc.input), func(t *testing.T) {
			var response bytes.Buffer
			u, p, err := loginArgs(tc.input, bufio.NewReader(strings.NewReader(tc.continuation)), &response)
			if (err != nil) != tc.bad || (!tc.bad && (u != tc.user || p != tc.password)) {
				t.Fatalf("unexpected LOGIN parse: err=%v", err)
			}
		})
	}
}

func TestProxyRequiresValidCertificateAndRespectsOutboundPolicy(t *testing.T) {
	s, _, _ := proxyFixture(t)
	s.Config.MailProxyHostname = "wrong.example.test"
	if s.Start() == nil {
		t.Fatal("hostname mismatch accepted")
	}
	s.Config.MailProxyHostname = "proxy.example.test"
	s.Config.MailProxyKeyFile = "/does-not-exist"
	if s.Start() == nil {
		t.Fatal("missing key accepted")
	}
	if _, _, err := s.connectSMTP(context.Background(), Target{Host: "127.0.0.1", Port: 465, Security: "tls"}); err == nil {
		t.Fatal("outbound port policy bypassed")
	}
}

func TestSMTPRelayKeepsProviderFailureClassAndSupportsLogin(t *testing.T) {
	s, id, options := proxyFixture(t)
	target, messages := smtpProvider(t, s, options, "tls", "LOGIN")
	if _, err := s.Save(id, testPassword, Targets{SMTP: &target}, "*"); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		recipient, body string
		code            int
	}{
		{"later@example.test", "Hello", 451},
		{"gone@example.test", "Hello", 554},
		{"to@example.test", "reject-temporarily", 451},
		{"to@example.test", "reject-permanently", 554},
		{"to@example.test", "Hello", 0},
	} {
		client, err := gosmtp.DialTLS(s.listeners[1].Addr().String(), options)
		if err != nil {
			t.Fatal(err)
		}
		if err = client.Auth(sasl.NewPlainClient("", "alice@example.test", testPassword)); err != nil {
			t.Fatal(err)
		}
		err = client.SendMail(target.SenderEmail, []string{test.recipient}, strings.NewReader("From: "+target.SenderEmail+"\r\n\r\n"+test.body+"\r\n"))
		_ = client.Close()
		var reply *gosmtp.SMTPError
		if test.code == 0 {
			if err != nil {
				t.Fatal(err)
			}
		} else if !errors.As(err, &reply) || reply.Code != test.code {
			t.Fatalf("%s %s: got %v, want %d", test.recipient, test.body, err, test.code)
		}
	}
	select {
	case <-messages:
	case <-time.After(time.Second):
		t.Fatal("accepted message missing")
	}
}
