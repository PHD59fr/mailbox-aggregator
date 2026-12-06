package mailproxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/google/uuid"
)

const imapMailboxRoot = "Mailboxes"

var (
	errIMAPUnavailable = &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeUnavailable, Text: "Mailbox provider unavailable"}
	errIMAPFolder      = &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeNonExistent, Text: "No such selectable mailbox"}
	errIMAPCrossRoute  = &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeCannot, Text: "Choose a destination in the same mailbox"}
)

func (s *Service) serveIMAPMailboxes(raw, secure net.Conn, reader *bufio.Reader, id uuid.UUID, revision, tag string, targets []Target) {
	ctx, cleanup, err := s.trackIMAP(raw, id, revision)
	if err != nil {
		_ = reply(secure, "%s NO [UNAVAILABLE] Mailboxes unavailable; check proxy settings", tag)
		return
	}
	defer cleanup()

	session := &imapMailboxSession{service: s, ctx: ctx}
	for _, target := range targets {
		session.routes = append(session.routes, imapMailboxRoute{target: target, root: imapRouteName(target)})
	}
	server := imapserver.New(&imapserver.Options{
		Caps: imap.CapSet{
			imap.CapIMAP4rev1: {}, imap.CapNamespace: {}, imap.CapUIDPlus: {},
			imap.CapSpecialUse: {}, imap.CapListExtended: {}, imap.CapListStatus: {},
		},
		Logger: imapMailboxLogger{s},
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return session, &imapserver.GreetingData{PreAuth: true}, nil
		},
	})
	defer server.Close()
	// The protocol handler has already read LOGIN/AUTHENTICATE. Preserve any
	// pipelined input and turn the library's PREAUTH greeting into its tagged reply.
	_ = server.Serve(&imapHandoff{
		Conn: secure, reader: reader, tag: tag,
		done: make(chan struct{}),
	})
}

type imapMailboxLogger struct{ service *Service }

func (l imapMailboxLogger) Printf(string, ...any) {
	if l.service.Logger != nil {
		l.service.Logger.Debug("IMAP gateway protocol session ended with an error")
	}
}

type imapHandoff struct {
	net.Conn
	reader   *bufio.Reader
	tag      string
	accepted bool
	done     chan struct{}
	closed   sync.Once
}

func (c *imapHandoff) Accept() (net.Conn, error) {
	if !c.accepted {
		c.accepted = true
		return c, nil
	}
	<-c.done
	return nil, net.ErrClosed
}

func (c *imapHandoff) Addr() net.Addr { return c.LocalAddr() }
func (c *imapHandoff) Close() error {
	err := c.Conn.Close()
	// Serve and the library both own a close path.
	c.closed.Do(func() { close(c.done) })
	return err
}

func (c *imapHandoff) Read(p []byte) (int, error) { return c.reader.Read(p) }
func (c *imapHandoff) Write(p []byte) (int, error) {
	if c.tag != "" {
		greeting, ok := bytes.CutPrefix(p, []byte("* PREAUTH "))
		if !ok {
			return 0, errors.New("invalid IMAP handoff greeting")
		}
		_, err := c.Conn.Write(append([]byte(c.tag+" OK "), greeting...))
		c.tag = ""
		if err != nil {
			return 0, err
		}
		return len(p), nil
	}
	return c.Conn.Write(p)
}

type imapMailboxRoute struct {
	target    Target
	root      string
	delimiter rune
	known     bool
}

type imapMailboxSession struct {
	service  *Service
	ctx      context.Context
	routes   []imapMailboxRoute
	mu       sync.Mutex // IDLE runs on a separate goroutine.
	selected *imapMailboxRoute
	upstream *imapMailboxClient
	readOnly bool
}

func imapRouteName(target Target) string {
	// The provider login identifies the folder group across display-name edits.
	name := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune("/%*", r) {
			return ' '
		}
		return r
	}, target.Username)
	if runes := []rune(name); len(runes) > 80 {
		name = string(runes[:80])
	}
	digest := sha256.Sum256([]byte(target.ID))
	return fmt.Sprintf("%s/%s [%x]", imapMailboxRoot, strings.TrimSpace(name), digest[:8])
}

func (s *imapMailboxSession) route(name string) (*imapMailboxRoute, string, error) {
	if strings.EqualFold(name, "INBOX") {
		return &s.routes[0], "INBOX", nil
	}
	for i := range s.routes {
		route := &s.routes[i]
		if folder, ok := strings.CutPrefix(name, route.root+"/"); ok && folder != "" {
			return route, folder, nil
		}
	}
	return nil, "", errIMAPFolder
}

var escapeIMAPFolder = strings.NewReplacer("~", "~7e", "/", "~2f")
var unescapeIMAPFolder = strings.NewReplacer("~7e", "~", "~2f", "/")

func (r *imapMailboxRoute) expose(name string) string {
	if strings.EqualFold(name, "INBOX") {
		name = "INBOX"
	}
	parts := []string{name}
	if r.delimiter != 0 {
		parts = strings.Split(name, string(r.delimiter))
	}
	for i := range parts {
		parts[i] = escapeIMAPFolder.Replace(parts[i])
	}
	return r.root + "/" + strings.Join(parts, "/")
}

func (r *imapMailboxRoute) folder(name string) (string, error) {
	parts := strings.Split(name, "/")
	if r.delimiter == 0 && len(parts) != 1 {
		return "", errIMAPFolder
	}
	for i := range parts {
		parts[i] = unescapeIMAPFolder.Replace(parts[i])
		if parts[i] == "" || strings.ContainsAny(parts[i], "\x00\r\n") || (r.delimiter != 0 && strings.ContainsRune(parts[i], r.delimiter)) {
			return "", errIMAPFolder
		}
	}
	if len(parts) == 1 && strings.EqualFold(parts[0], "INBOX") {
		return "INBOX", nil
	}
	return strings.Join(parts, string(r.delimiter)), nil
}

// The default INBOX may be assigned to a different provider when settings
// change. Bind UIDVALIDITY to that provider identity before showing its UIDs.
func (r *imapMailboxRoute) validity(value uint32) uint32 {
	if value == 0 {
		return 0
	}
	digest := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%d\x00%s\x00%d", r.target.ID, r.target.Host, r.target.Port, r.target.Username, value))
	return max(1, binary.BigEndian.Uint32(digest[:]))
}

func (s *imapMailboxSession) Namespace() (*imap.NamespaceData, error) {
	return &imap.NamespaceData{Personal: []imap.NamespaceDescriptor{{Delim: '/'}}}, nil
}

func (s *imapMailboxSession) Login(string, string) error { return imapserver.ErrAuthFailed }

func (s *imapMailboxSession) Close() error { return s.Unselect() }

func (s *imapMailboxSession) Unselect() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.upstream != nil {
		s.upstream.close()
		s.upstream = nil
	}
	s.selected = nil
	s.readOnly = false
	return nil
}

func (s *imapMailboxSession) connection(route *imapMailboxRoute) (*imapMailboxClient, func(), error) {
	if route == s.selected {
		return s.upstream, func() {}, nil
	}
	client, err := s.connect(route)
	if err != nil {
		return nil, nil, err
	}
	return client, client.close, nil
}

func (s *imapMailboxSession) openFolder(name string) (*imapMailboxRoute, *imapMailboxClient, string, func(), error) {
	route, folder, err := s.route(name)
	if err != nil {
		return nil, nil, "", nil, err
	}
	client, closeClient, err := s.connection(route)
	if err != nil {
		return nil, nil, "", nil, err
	}
	folder, err = route.folder(folder)
	if err != nil {
		closeClient()
		return nil, nil, "", nil, err
	}
	return route, client, folder, closeClient, nil
}

func (s *imapMailboxSession) Select(name string, opts *imap.SelectOptions) (*imap.SelectData, error) {
	route, client, folder, closeClient, err := s.openFolder(name)
	if err != nil {
		return nil, err
	}
	data, err := client.Select(folder, opts).Wait()
	if err != nil {
		closeClient()
		return nil, providerIMAPError(err)
	}
	s.mu.Lock()
	s.selected, s.upstream, s.readOnly = route, client, opts.ReadOnly
	s.mu.Unlock()
	data.UIDValidity = route.validity(data.UIDValidity)
	data.List = nil
	return data, nil
}

func providerIMAPError(err error) error {
	if err == nil {
		return nil
	}
	var status *imap.Error
	if errors.As(err, &status) {
		// Avoid returning provider diagnostics, which may contain private data.
		response := &imap.Error{Type: imap.StatusResponseTypeNo, Text: "Mailbox provider rejected the command"}
		switch status.Code {
		case imap.ResponseCodeAlreadyExists, imap.ResponseCodeNonExistent, imap.ResponseCodeTryCreate,
			imap.ResponseCodeOverQuota, imap.ResponseCodeNoPerm, imap.ResponseCodeHasChildren,
			imap.ResponseCodeCannot, imap.ResponseCodeUnavailable, imap.ResponseCodeTooBig:
			response.Code = status.Code
		}
		return response
	}
	return errIMAPUnavailable
}

type imapProviderConn struct {
	net.Conn
	reader io.Reader
	writer io.Writer
}

func (c *imapProviderConn) Read(p []byte) (int, error)  { return c.reader.Read(p) }
func (c *imapProviderConn) Write(p []byte) (int, error) { return c.writer.Write(p) }

func (s *imapMailboxSession) connect(route *imapMailboxRoute) (*imapMailboxClient, error) {
	ctx, cancel := context.WithTimeout(s.ctx, 20*time.Second)
	defer cancel()
	remote, err := s.service.connectIMAP(ctx, route.target)
	if err != nil {
		return nil, errIMAPUnavailable
	}
	wire := &imapProviderConn{
		Conn: remote.conn, writer: remote.writer,
		reader: io.MultiReader(strings.NewReader("* PREAUTH Provider session ready\r\n"), remote.reader),
	}
	client := newIMAPMailboxClient(s.ctx, wire)
	if !route.known {
		cmd := client.List("", "", nil)
		for data := cmd.Next(); data != nil; data = cmd.Next() {
			route.delimiter, route.known = data.Delim, true
		}
		if err := cmd.Close(); err != nil || !route.known {
			client.close()
			return nil, errIMAPUnavailable
		}
	}
	return client, nil
}
