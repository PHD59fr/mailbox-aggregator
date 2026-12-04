package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/example/mail-aggregator/internal/filestore"
	"github.com/example/mail-aggregator/internal/mailproxy"
	"github.com/gin-gonic/gin"
)

func (h *handlers) proxySettings(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if h.deps.Proxy == nil {
		setResourceRevision(c, "*")
		c.JSON(200, mailproxy.Status{IMAPPort: 993, SMTPPort: 465, WebURL: h.deps.Config.PublicURL})
		return
	}
	status, revision, err := h.deps.Proxy.Status(mustSession(c).UserID)
	if err != nil {
		fileError(c, err)
		return
	}
	setResourceRevision(c, revision)
	c.JSON(200, status)
}

func (h *handlers) saveProxySettings(c *gin.Context) {
	if h.deps.Proxy == nil || (!h.deps.Config.IMAPProxyEnabled && !h.deps.Config.SMTPProxyEnabled) {
		respondError(c, 409, "PROXY_UNAVAILABLE", "Mail proxies are disabled on this server.")
		return
	}
	var input struct {
		Password        string `json:"password"`
		CurrentPassword string `json:"current_password"`
		ReplacePassword bool   `json:"replace_password"`
		mailproxy.Targets
	}
	if c.ShouldBindJSON(&input) != nil {
		respondError(c, 400, "INVALID_INPUT", "Invalid proxy settings.")
		return
	}
	limit := h.deps.Config.MaxAccounts
	if limit <= 0 {
		limit = 20
	}
	mailboxes, senders := input.Receiving(), input.Sending()
	if (input.IMAP != nil && len(input.Mailboxes) > 0) || (input.SMTP != nil && len(input.Senders) > 0) {
		respondError(c, 400, "INVALID_INPUT", "Invalid proxy settings.")
		return
	}
	if len(mailboxes) > limit {
		respondError(c, 400, "INVALID_INPUT", "Too many mailboxes.")
		return
	}
	if len(senders) > limit {
		respondError(c, 400, "INVALID_INPUT", "Too many sender addresses.")
		return
	}
	if (len(mailboxes) > 0 && input.AccountsRevision == "") || (len(senders) > 0 && input.SMTPRevision == "") {
		respondError(c, 428, "REVISION_REQUIRED", "Reload provider identities before configuring client access.")
		return
	}
	for _, target := range append(mailboxes, senders...) {
		if target.ID == "" || target.Username == "" || len(target.Username) > 512 || len(target.Password) < 1 || len(target.Password) > 4096 || strings.ContainsAny(target.Username+target.Password, "\x00\r\n") || (target.Security != "tls" && target.Security != "starttls") {
			respondError(c, 400, "INVALID_INPUT", "Choose a saved identity with a valid password and TLS configuration.")
			return
		}
		if _, err := h.deps.Outbound.ResolveFirst(c.Request.Context(), target.Host, target.Port); err != nil {
			credentialError(c, err)
			return
		}
	}
	h.writeProxy(c, input.Password, input.Targets, false, input.ReplacePassword, input.CurrentPassword)
}

func (h *handlers) disableProxy(c *gin.Context) {
	if h.deps.Proxy == nil {
		c.Status(http.StatusNoContent)
		return
	}
	h.writeProxy(c, "", mailproxy.Targets{}, true, false, "")
}

func (h *handlers) writeProxy(c *gin.Context, password string, targets mailproxy.Targets, revoke, replacePassword bool, currentPassword string) {
	c.Header("Cache-Control", "no-store")
	expected := strings.TrimSpace(c.GetHeader("If-Match"))
	if expected == "" {
		respondError(c, 428, "REVISION_REQUIRED", "Reload proxy settings before saving.")
		return
	}
	session := mustSession(c)
	var revision string
	var err error
	if revoke {
		revision, err = h.deps.Proxy.Save(session.UserID, "", mailproxy.Targets{}, expected, session.AuthRevision)
	} else {
		revision, err = h.deps.Proxy.SaveAccess(session.UserID, password, targets, expected, replacePassword, currentPassword, session.AuthRevision)
	}
	if err != nil {
		if errors.Is(err, filestore.ErrConflict) {
			fileError(c, err)
			return
		}
		if errors.Is(err, mailproxy.ErrProxyPassword) {
			respondError(c, 400, "PROXY_PASSWORD_MISMATCH", "Enter your current proxy password to update access.")
			return
		}
		respondError(c, 400, "PROXY_SAVE_FAILED", "Could not save proxy settings. Use a dedicated password of at least 16 characters and available identities.")
		return
	}
	setResourceRevision(c, revision)
	c.Status(http.StatusNoContent)
}
