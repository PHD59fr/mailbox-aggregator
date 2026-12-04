package mailproxy

import (
	"bufio"
	"context"
	"io"
	"net"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	legacyimap "github.com/emersion/go-imap"
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
)

type imapMailboxUpdate struct {
	expunge bool
	write   func(*imapserver.UpdateWriter) error
}

type imapMailboxClient struct {
	*imapclient.Client
	abort           func()
	close           func()
	updates         chan imapMailboxUpdate
	deferredUpdates []imapMailboxUpdate
}

func newIMAPMailboxClient(ctx context.Context, conn net.Conn) *imapMailboxClient {
	client := &imapMailboxClient{updates: make(chan imapMailboxUpdate, 256)}
	queue := func(update imapMailboxUpdate) {
		select {
		case client.updates <- update:
		default:
			// A client that cannot keep up must resync its message sequence numbers.
			_ = conn.Close()
		}
	}
	client.Client = imapclient.New(conn, &imapclient.Options{
		UnilateralDataHandler: &imapclient.UnilateralDataHandler{
			Expunge: func(seq uint32) {
				queue(imapMailboxUpdate{expunge: true, write: func(w *imapserver.UpdateWriter) error { return w.WriteExpunge(seq) }})
			},
			Mailbox: func(data *imapclient.UnilateralDataMailbox) {
				if data.NumMessages != nil {
					queue(imapMailboxUpdate{write: func(w *imapserver.UpdateWriter) error { return w.WriteNumMessages(*data.NumMessages) }})
				}
				if data.Flags != nil {
					queue(imapMailboxUpdate{write: func(w *imapserver.UpdateWriter) error { return w.WriteMailboxFlags(data.Flags) }})
				}
			},
			Fetch: func(msg *imapclient.FetchMessageData) {
				var uid imap.UID
				var flags []imap.Flag
				for item := msg.Next(); item != nil; item = msg.Next() {
					switch item := item.(type) {
					case imapclient.FetchItemDataUID:
						uid = item.UID
					case imapclient.FetchItemDataFlags:
						flags = item.Flags
					}
				}
				if flags != nil {
					queue(imapMailboxUpdate{write: func(w *imapserver.UpdateWriter) error { return w.WriteMessageFlags(msg.SeqNum, uid, flags) }})
				}
			},
		},
	})
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	client.abort = func() { _ = conn.Close() }
	client.close = func() {
		stop()
		_ = client.Close()
	}
	return client
}

func (s *imapMailboxSession) List(w *imapserver.ListWriter, ref string, patterns []string, options *imap.ListOptions) error {
	if len(patterns) == 0 {
		return w.WriteList(&imap.ListData{Delim: '/', Attrs: []imap.MailboxAttr{imap.MailboxAttrNoSelect}})
	}
	qualified := make([]imapListPattern, 0, len(patterns))
	for _, pattern := range patterns {
		qualified = append(qualified, qualifyIMAPListPattern(ref, pattern))
	}
	pattern, err := compileIMAPListPattern(qualified)
	if err != nil {
		return &imap.Error{Type: imap.StatusResponseTypeBad, Text: "Invalid LIST pattern"}
	}
	matches := pattern.MatchString
	writeContainer := func(name string) error {
		if !options.SelectSpecialUse && !options.SelectSubscribed && matches(name) {
			return w.WriteList(&imap.ListData{Mailbox: name, Delim: '/', Attrs: []imap.MailboxAttr{imap.MailboxAttrNoSelect, imap.MailboxAttrHasChildren}})
		}
		return nil
	}
	if options.SelectRemote {
		return nil
	}
	if err := writeContainer(imapMailboxRoot); err != nil {
		return err
	}
	type listing struct {
		route        *imapMailboxRoute
		includeInbox bool
	}
	var routes []listing
	for i := range s.routes {
		route := &s.routes[i]
		if err := writeContainer(route.root); err != nil {
			return err
		}
		includeInbox := i == 0 && matches("INBOX")
		if includeInbox || slices.ContainsFunc(qualified, func(pattern imapListPattern) bool {
			return mayMatchIMAPDescendant(pattern, route.root+"/")
		}) {
			routes = append(routes, listing{route, includeInbox})
		}
	}
	var writerMu sync.Mutex
	write := func(data *imap.ListData) error {
		writerMu.Lock()
		defer writerMu.Unlock()
		return w.WriteList(data)
	}
	var workers sync.WaitGroup
	slots := make(chan struct{}, 4)
	results := make(chan error, len(routes))
	for _, item := range routes {
		slots <- struct{}{}
		workers.Go(func() {
			defer func() { <-slots }()
			results <- s.listFolders(write, item.route, item.includeInbox, qualified, matches, options)
		})
	}
	workers.Wait()
	close(results)
	// A successful but incomplete listing can make clients discard cached folders.
	for err := range results {
		if err != nil {
			return err
		}
	}
	return nil
}

type imapListPattern struct {
	reference string
	pattern   string
}

func qualifyIMAPListPattern(ref, pattern string) imapListPattern {
	if absolute, ok := strings.CutPrefix(pattern, "/"); ok {
		ref, pattern = "", absolute
	}
	if ref != "" {
		ref = strings.TrimSuffix(ref, "/") + "/"
	}
	if ref == "" && strings.EqualFold(pattern, "INBOX") {
		pattern = "INBOX"
	}
	return imapListPattern{reference: ref, pattern: pattern}
}

func mayMatchIMAPDescendant(p imapListPattern, pathPrefix string) bool {
	literal, _, hasWildcard := strings.Cut(p.pattern, "*")
	if i := strings.IndexByte(literal, '%'); i >= 0 {
		literal, hasWildcard = literal[:i], true
	}
	literal = p.reference + literal
	if strings.HasPrefix(literal, pathPrefix) {
		return len(literal) > len(pathPrefix) || hasWildcard
	}
	if !hasWildcard || !strings.HasPrefix(pathPrefix, literal) {
		return false
	}
	// Only * can absorb a hierarchy separator.
	return strings.ContainsRune(p.pattern, '*') || strings.Count(p.reference, "/")+strings.Count(p.pattern, "/") >= strings.Count(pathPrefix, "/")
}

// IMAP uses * for all levels of the hierarchy and % for a single level.
func compileIMAPListPattern(patterns []imapListPattern) (*regexp.Regexp, error) {
	var expression strings.Builder
	expression.WriteString("^(?:")
	for i, entry := range patterns {
		if i > 0 {
			expression.WriteByte('|')
		}
		expression.WriteString(regexp.QuoteMeta(entry.reference))
		for pattern := entry.pattern; len(pattern) != 0; {
			i := strings.IndexAny(pattern, "*%")
			if i < 0 {
				expression.WriteString(regexp.QuoteMeta(pattern))
				break
			}
			expression.WriteString(regexp.QuoteMeta(pattern[:i]))
			if pattern[i] == '*' {
				expression.WriteString("(?s:.*)")
			} else {
				expression.WriteString("[^/]*")
			}
			pattern = pattern[i+1:]
		}
	}
	expression.WriteString(")$")
	return regexp.Compile(expression.String())
}

func (s *imapMailboxSession) listFolders(write func(*imap.ListData) error, route *imapMailboxRoute, includeInbox bool, patterns []imapListPattern, matches func(string) bool, options *imap.ListOptions) error {
	client, closeClient, err := s.connection(route)
	if err != nil {
		return err
	}
	defer closeClient()

	caps := client.Caps()
	serverOptions := &imap.ListOptions{
		SelectSubscribed:     options.SelectSubscribed && caps.Has(imap.CapListExtended),
		SelectRecursiveMatch: options.SelectRecursiveMatch && caps.Has(imap.CapListExtended),
		ReturnSubscribed:     options.ReturnSubscribed && caps.Has(imap.CapListExtended),
		SelectSpecialUse:     options.SelectSpecialUse && caps.Has(imap.CapSpecialUse),
		ReturnSpecialUse:     caps.Has(imap.CapSpecialUse),
	}
	if caps.Has(imap.CapListStatus) && options.ReturnStatus != nil && !options.ReturnStatus.NumRecent {
		serverOptions.ReturnStatus = options.ReturnStatus
	}
	query := "*"
	if len(patterns) == 1 && !options.SelectRecursiveMatch && !strings.ContainsAny(patterns[0].pattern, "*%") {
		name := patterns[0].reference + patterns[0].pattern
		if includeInbox {
			query = "INBOX"
		} else if folder, ok := strings.CutPrefix(name, route.root+"/"); ok {
			if upstream, err := route.folder(folder); err == nil && !strings.ContainsAny(upstream, "*%") {
				query = upstream
			}
		}
	}
	var subscriptions map[string]*imap.ListData
	if !caps.Has(imap.CapListExtended) && (options.SelectSubscribed || options.ReturnSubscribed) {
		subscriptions, err = s.legacySubscriptions(route, query)
		if err != nil {
			return err
		}
	}
	cmd := client.List("", query, serverOptions)
	// Cache only metadata so STATUS can run after a legacy upstream's LIST.
	folders := make([]*imap.ListData, 0)
	for data := cmd.Next(); data != nil; data = cmd.Next() {
		if !matches(route.expose(data.Mailbox)) && !(includeInbox && strings.EqualFold(data.Mailbox, "INBOX")) {
			continue
		}
		if subscriptions != nil {
			key := subscriptionKey(data.Mailbox)
			_, subscribed := subscriptions[key]
			if options.SelectSubscribed && !subscribed {
				continue
			}
			if subscribed {
				if !slices.Contains(data.Attrs, imap.MailboxAttrSubscribed) {
					data.Attrs = append(data.Attrs, imap.MailboxAttrSubscribed)
				}
				delete(subscriptions, key)
			}
		}
		if len(folders) == 10000 {
			client.abort()
			_ = cmd.Close()
			return errIMAPUnavailable
		}
		folders = append(folders, data)
	}
	if err := cmd.Close(); err != nil {
		return providerIMAPError(err)
	}
	if options.SelectSubscribed && !options.SelectSpecialUse {
		for _, data := range subscriptions {
			if matches(route.expose(data.Mailbox)) || (includeInbox && strings.EqualFold(data.Mailbox, "INBOX")) {
				if !slices.Contains(data.Attrs, imap.MailboxAttrNoSelect) {
					data.Attrs = append(data.Attrs, imap.MailboxAttrNoSelect)
				}
				folders = append(folders, data)
			}
		}
	}
	for _, data := range folders {
		if options.ReturnStatus != nil && data.Status == nil && !slices.Contains(data.Attrs, imap.MailboxAttrNoSelect) {
			data.Status, _ = statusIMAPFolder(client, data.Mailbox, options.ReturnStatus)
		}
		if data.Status != nil && !completeIMAPStatus(data.Status, options.ReturnStatus) {
			data.Status = nil
		}
		if data.Status != nil {
			data.Status.UIDValidity = route.validity(data.Status.UIDValidity)
		}
		data.Delim, data.OldName = '/', ""
		if name := route.expose(data.Mailbox); matches(name) {
			entry := *data
			entry.Mailbox = name
			if entry.Status != nil {
				status := *entry.Status
				status.Mailbox = name
				entry.Status = &status
			}
			if err := write(&entry); err != nil {
				return err
			}
		}
		if includeInbox && strings.EqualFold(data.Mailbox, "INBOX") {
			data.Mailbox = "INBOX"
			data.Attrs = append(slices.DeleteFunc(data.Attrs, func(attr imap.MailboxAttr) bool {
				return attr == imap.MailboxAttrHasChildren || attr == imap.MailboxAttrHasNoChildren || attr == imap.MailboxAttrNoInferiors
			}), imap.MailboxAttrNoInferiors)
			if data.Status != nil {
				data.Status.Mailbox = "INBOX"
			}
			if err := write(data); err != nil {
				return err
			}
		}
	}
	return nil
}

func subscriptionKey(name string) string {
	if strings.EqualFold(name, "INBOX") {
		return "INBOX"
	}
	return name
}

// The v2 client has no LSUB method. Use a separate authenticated connection
// and the legacy response parser, including support for literals and modified UTF-7.
func (s *imapMailboxSession) legacySubscriptions(route *imapMailboxRoute, query string) (map[string]*imap.ListData, error) {
	ctx, cancel := context.WithTimeout(s.ctx, 20*time.Second)
	defer cancel()
	remote, err := s.service.connectIMAP(ctx, route.target)
	if err != nil {
		return nil, errIMAPUnavailable
	}
	defer remote.conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = remote.conn.Close() })
	defer stop()

	// LSUB requires a quoted pattern. Fall back to an unscoped listing for
	// names that cannot be sent directly as an ASCII quoted string.
	if strings.ContainsFunc(query, func(r rune) bool { return r < 32 || r >= 127 || r == '&' }) {
		query = "*"
	}
	query = strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(query)
	if err := reply(remote.writer, `px3 LSUB "" "%s"`, query); err != nil {
		return nil, errIMAPUnavailable
	}
	reader := legacyimap.NewReader(bufio.NewReader(io.LimitReader(remote.reader, 8<<20)))
	reader.MaxLiteralSize = maxLine
	folders := make(map[string]*imap.ListData)
	for range 10001 {
		response, err := legacyimap.ReadResp(reader)
		if err != nil {
			break
		}
		if status, ok := response.(*legacyimap.StatusResp); ok {
			if status.Tag == "px3" && status.Type == legacyimap.StatusRespOk {
				return folders, nil
			}
			if status.Tag == "px3" || status.Type == legacyimap.StatusRespBye {
				break
			}
		}
		if name, fields, ok := legacyimap.ParseNamedResp(response); ok && name == "LSUB" {
			var mailbox legacyimap.MailboxInfo
			if err := mailbox.Parse(fields); err != nil {
				break
			}
			data := &imap.ListData{Mailbox: mailbox.Name, Attrs: []imap.MailboxAttr{imap.MailboxAttrSubscribed}}
			for _, attr := range mailbox.Attributes {
				if !strings.EqualFold(attr, string(imap.MailboxAttrSubscribed)) {
					data.Attrs = append(data.Attrs, imap.MailboxAttr(attr))
				}
			}
			folders[subscriptionKey(mailbox.Name)] = data
		}
	}
	return nil, errIMAPUnavailable
}

func statusIMAPFolder(client *imapMailboxClient, folder string, opts *imap.StatusOptions) (*imap.StatusData, error) {
	options := *opts
	options.NumRecent = false
	if opts.NumRecent {
		// RECENT is obsolete and the upstream client cannot request it.
		options.NumMessages = true
	}
	data, err := client.Status(folder, &options).Wait()
	if err == nil && opts.NumRecent {
		data.NumRecent = new(uint32)
	}
	if err == nil && (data.Mailbox == "" || !completeIMAPStatus(data, opts)) {
		return nil, errIMAPUnavailable
	}
	return data, err
}

func completeIMAPStatus(data *imap.StatusData, opts *imap.StatusOptions) bool {
	return opts == nil || ((!opts.NumMessages || data.NumMessages != nil) &&
		(!opts.NumUnseen || data.NumUnseen != nil) && (!opts.NumRecent || data.NumRecent != nil) &&
		(!opts.NumDeleted || data.NumDeleted != nil) && (!opts.Size || data.Size != nil) &&
		(!opts.DeletedStorage || data.DeletedStorage != nil))
}

func (s *imapMailboxSession) Status(name string, opts *imap.StatusOptions) (*imap.StatusData, error) {
	route, client, folder, closeClient, err := s.openFolder(name)
	if err != nil {
		return nil, err
	}
	defer closeClient()
	data, err := statusIMAPFolder(client, folder, opts)
	if err != nil {
		return nil, providerIMAPError(err)
	}
	data.Mailbox = name
	data.UIDValidity = route.validity(data.UIDValidity)
	return data, nil
}

func (s *imapMailboxSession) Create(name string, options *imap.CreateOptions) error {
	_, client, folder, closeClient, err := s.openFolder(name)
	if err != nil {
		return err
	}
	defer closeClient()
	return providerIMAPError(client.Create(folder, options).Wait())
}

func (s *imapMailboxSession) Delete(name string) error {
	_, client, folder, closeClient, err := s.openFolder(name)
	if err != nil {
		return err
	}
	defer closeClient()
	return providerIMAPError(client.Delete(folder).Wait())
}

func (s *imapMailboxSession) Rename(name, newName string, options *imap.RenameOptions) error {
	route, client, folder, closeClient, err := s.openFolder(name)
	if err != nil {
		return err
	}
	defer closeClient()
	dest, err := s.destination(route, newName)
	if err != nil {
		return err
	}
	return providerIMAPError(client.Rename(folder, dest, options).Wait())
}

func (s *imapMailboxSession) Subscribe(name string) error {
	_, client, folder, closeClient, err := s.openFolder(name)
	if err != nil {
		return err
	}
	defer closeClient()
	return providerIMAPError(client.Subscribe(folder).Wait())
}

func (s *imapMailboxSession) Unsubscribe(name string) error {
	_, client, folder, closeClient, err := s.openFolder(name)
	if err != nil {
		return err
	}
	defer closeClient()
	return providerIMAPError(client.Unsubscribe(folder).Wait())
}

func (s *imapMailboxSession) Append(name string, r imap.LiteralReader, options *imap.AppendOptions) (*imap.AppendData, error) {
	route, client, folder, closeClient, err := s.openFolder(name)
	if err != nil {
		return nil, err
	}
	defer closeClient()
	cmd := client.Append(folder, r.Size(), options)
	if _, err := io.Copy(cmd, r); err != nil {
		client.abort()
		_ = cmd.Close()
		return nil, providerIMAPError(err)
	}
	if err := cmd.Close(); err != nil {
		return nil, providerIMAPError(err)
	}
	data, err := cmd.Wait()
	if err != nil {
		return nil, providerIMAPError(err)
	}
	if data.UIDValidity == 0 {
		return nil, nil
	}
	data.UIDValidity = route.validity(data.UIDValidity)
	return data, nil
}

func (s *imapMailboxSession) destination(source *imapMailboxRoute, name string) (string, error) {
	route, folder, err := s.route(name)
	if err != nil {
		return "", err
	}
	if source != route {
		return "", errIMAPCrossRoute
	}
	return route.folder(folder)
}

func (s *imapMailboxSession) Copy(set imap.NumSet, dest string) (*imap.CopyData, error) {
	folder, err := s.destination(s.selected, dest)
	if err != nil {
		return nil, err
	}
	data, err := s.upstream.Copy(set, folder).Wait()
	if err != nil {
		return nil, providerIMAPError(err)
	}
	if data.UIDValidity == 0 {
		return nil, nil
	}
	data.UIDValidity = s.selected.validity(data.UIDValidity)
	return data, nil
}

func (s *imapMailboxSession) Search(kind imapserver.NumKind, criteria *imap.SearchCriteria, options *imap.SearchOptions) (*imap.SearchData, error) {
	if !s.upstream.Caps().Has(imap.CapESearch) {
		// The server supplies a default ReturnAll even for a basic SEARCH.
		// Older providers only understand the command without RETURN.
		options = nil
	}
	var cmd *imapclient.SearchCommand
	if kind == imapserver.NumKindUID {
		cmd = s.upstream.UIDSearch(criteria, options)
	} else {
		cmd = s.upstream.Search(criteria, options)
	}
	data, err := cmd.Wait()
	return data, providerIMAPError(err)
}

func (s *imapMailboxSession) Fetch(w *imapserver.FetchWriter, set imap.NumSet, options *imap.FetchOptions) error {
	return s.upstream.relayFetch(w, s.upstream.Fetch(set, options), options.BodySection)
}

func (s *imapMailboxSession) Store(w *imapserver.FetchWriter, set imap.NumSet, flags *imap.StoreFlags, options *imap.StoreOptions) error {
	if s.readOnly {
		return &imap.Error{Type: imap.StatusResponseTypeNo, Code: "READ-ONLY", Text: "Mailbox is read-only"}
	}
	return s.upstream.relayFetch(w, s.upstream.Store(set, flags, options), nil)
}

func (c *imapMailboxClient) relayFetch(w *imapserver.FetchWriter, cmd *imapclient.FetchCommand, sections []*imap.FetchItemBodySection) error {
	defer cmd.Close()
	for msg := cmd.Next(); msg != nil; msg = cmd.Next() {
		writer := w.CreateMessage(msg.SeqNum)
		err := relayIMAPFetchItems(writer, msg, sections)
		if replyErr := writer.Close(); replyErr != nil {
			c.abort()
			return replyErr
		}
		if err != nil {
			c.abort()
			return errIMAPUnavailable
		}
	}
	return providerIMAPError(cmd.Close())
}

func relayIMAPFetchItems(w *imapserver.FetchResponseWriter, msg *imapclient.FetchMessageData, sections []*imap.FetchItemBodySection) error {
	for item := msg.Next(); item != nil; item = msg.Next() {
		switch item := item.(type) {
		case imapclient.FetchItemDataUID:
			w.WriteUID(item.UID)
		case imapclient.FetchItemDataFlags:
			w.WriteFlags(item.Flags)
		case imapclient.FetchItemDataEnvelope:
			w.WriteEnvelope(item.Envelope)
		case imapclient.FetchItemDataInternalDate:
			w.WriteInternalDate(item.Time)
		case imapclient.FetchItemDataRFC822Size:
			w.WriteRFC822Size(item.Size)
		case imapclient.FetchItemDataBodyStructure:
			w.WriteBodyStructure(item.BodyStructure)
		case imapclient.FetchItemDataBodySection:
			if item.Literal != nil {
				section := item.Section
				for _, requested := range sections {
					if item.MatchCommand(requested) {
						section = requested
						break
					}
				}
				out := w.WriteBodySection(section, item.Literal.Size())
				_, err := io.Copy(out, item.Literal)
				if closeErr := out.Close(); closeErr != nil {
					return closeErr
				}
				if err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (s *imapMailboxSession) Expunge(w *imapserver.ExpungeWriter, uids *imap.UIDSet) error {
	if s.readOnly {
		return nil
	}
	var cmd *imapclient.ExpungeCommand
	if uids == nil {
		cmd = s.upstream.Expunge()
	} else if !s.upstream.Caps().Has(imap.CapUIDPlus) {
		return &imap.Error{Type: imap.StatusResponseTypeNo, Code: "CANNOT", Text: "Mailbox provider does not support UID EXPUNGE"}
	} else {
		cmd = s.upstream.UIDExpunge(*uids)
	}
	defer cmd.Close()
	for seq := cmd.Next(); seq != 0; seq = cmd.Next() {
		if err := w.WriteExpunge(seq); err != nil {
			return err
		}
	}
	return providerIMAPError(cmd.Close())
}

func (s *imapMailboxSession) Poll(w *imapserver.UpdateWriter, allowExpunge bool) error {
	if s.upstream == nil {
		return nil
	}
	return s.upstream.poll(w, allowExpunge)
}

func (c *imapMailboxClient) poll(w *imapserver.UpdateWriter, allowExpunge bool) error {
	if allowExpunge {
		for _, update := range c.deferredUpdates {
			if err := update.write(w); err != nil {
				return err
			}
		}
		c.deferredUpdates = c.deferredUpdates[:0]
	}
	for {
		select {
		case update := <-c.updates:
			if !allowExpunge && (update.expunge || len(c.deferredUpdates) != 0) {
				if len(c.deferredUpdates) == cap(c.updates) {
					c.close()
					return errIMAPUnavailable
				}
				c.deferredUpdates = append(c.deferredUpdates, update)
			} else if err := update.write(w); err != nil {
				return err
			}
		case <-c.Closed():
			return errIMAPUnavailable
		default:
			return nil
		}
	}
}

func (s *imapMailboxSession) Idle(w *imapserver.UpdateWriter, stop <-chan struct{}) error {
	s.mu.Lock()
	client := s.upstream
	s.mu.Unlock()
	if client == nil {
		select {
		case <-stop:
		case <-s.ctx.Done():
		}
		return nil
	}
	if err := client.poll(w, true); err != nil {
		return err
	}
	if client.Caps().Has(imap.CapIdle) {
		// Flush updates that reached the provider before its IDLE began.
		if err := client.Noop().Wait(); err != nil {
			return providerIMAPError(err)
		}
		cmd, err := client.Idle()
		if err != nil {
			return providerIMAPError(err)
		}
		defer func() { _ = cmd.Close(); _ = cmd.Wait() }()
		return waitIMAPUpdates(w, stop, client)
	}
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return nil
		case <-client.Closed():
			return errIMAPUnavailable
		case <-ticker.C:
			if err := client.Noop().Wait(); err != nil {
				return providerIMAPError(err)
			}
		case update := <-client.updates:
			if err := update.write(w); err != nil {
				return err
			}
		}
	}
}

func waitIMAPUpdates(w *imapserver.UpdateWriter, stop <-chan struct{}, client *imapMailboxClient) error {
	for {
		select {
		case <-stop:
			return nil
		case <-client.Closed():
			return errIMAPUnavailable
		case update := <-client.updates:
			if err := update.write(w); err != nil {
				return err
			}
		}
	}
}
