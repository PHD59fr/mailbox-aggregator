package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/example/mail-aggregator/internal/filestore"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const submissionFile = "submissions.json"
const submissionRetention = 7 * 24 * time.Hour

type submission struct {
	Status    string    `json:"status"`
	StartedAt time.Time `json:"started_at,omitempty"`
	MessageID string    `json:"message_id,omitempty"`
}

func submissionTime(token string) (time.Time, bool) {
	stamp, id, ok := strings.Cut(token, "-")
	n, err := strconv.ParseInt(stamp, 10, 64)
	parsed, idErr := uuid.Parse(id)
	return time.Unix(n, 0), ok && err == nil && idErr == nil && parsed.String() == id && strconv.FormatInt(n, 10) == stamp
}

func (h *handlers) readSubmissions(id uuid.UUID) (map[string]submission, string, error) {
	data, revision, err := h.deps.Store.ReadUserFile(id, submissionFile)
	records := make(map[string]submission)
	if errors.Is(err, os.ErrNotExist) {
		return records, "*", nil
	}
	if err != nil {
		return nil, "", err
	}
	if err := json.Unmarshal(data, &records); err != nil {
		return nil, "", err
	}
	if records == nil {
		return nil, "", errors.New("invalid submission journal")
	}
	return records, revision, nil
}

func (h *handlers) submissionStatus(c *gin.Context) {
	token := c.Param("attempt")
	when, ok := submissionTime(token)
	if !ok {
		respondError(c, 400, "INVALID_INPUT", "Invalid submission identifier.")
		return
	}
	c.Header("Cache-Control", "no-store")
	records, _, err := h.readSubmissions(mustSession(c).UserID)
	if err != nil {
		fileError(c, err)
		return
	}
	result, found := records[token]
	if !found {
		result.Status = "missing"
		if time.Since(when) > submissionRetention {
			result.Status = "unknown"
		}
	}
	if result.Status == "pending" && time.Since(result.StartedAt) > 10*time.Minute {
		result.Status = "unknown"
	}
	c.JSON(http.StatusOK, gin.H{"status": result.Status, "message_id": result.MessageID})
}

// Claim the attempt before speaking SMTP. The file revision makes competing
// claims mutually exclusive, including after a process restart.
func (h *handlers) claimSubmission(c *gin.Context, token string) bool {
	if token == "" { // Existing API clients can omit the identifier.
		return true
	}
	when, ok := submissionTime(token)
	if !ok || when.After(time.Now().Add(5*time.Minute)) || time.Since(when) > submissionRetention {
		respondError(c, 409, "SUBMISSION_EXPIRED", "This sending attempt has expired. Check your provider before sending again.")
		return false
	}
	existing, err := h.writeSubmission(c, token, submission{Status: "pending", StartedAt: time.Now()}, true)
	if err != nil {
		respondError(c, 503, "SUBMISSION_UNAVAILABLE", "Could not record this sending attempt. Check its status before trying again.")
		return false
	}
	switch existing.Status {
	case "":
		return true
	case "sent":
		c.JSON(200, gin.H{"status": existing.Status, "message_id": existing.MessageID})
	case "failed":
		respondError(c, 502, "SMTP_SEND_FAILED", "The SMTP server could not send the message. Check its configuration and credentials.")
	default:
		respondError(c, 409, "SMTP_OUTCOME_UNKNOWN", "Delivery could not be confirmed. Check your SMTP provider before sending again.")
	}
	return false
}

func (h *handlers) recordSubmission(c *gin.Context, token string, result submission) {
	if token != "" {
		// The initial durable claim already prevents repeat delivery if the
		// final write fails. The status then remains uncertain.
		_, _ = h.writeSubmission(c, token, result, false)
	}
}

func (h *handlers) writeSubmission(c *gin.Context, token string, result submission, claim bool) (submission, error) {
	view := mustSession(c)
	for range 8 {
		records, revision, err := h.readSubmissions(view.UserID)
		if err != nil {
			return submission{}, err
		}
		if previous, found := records[token]; claim && found {
			return previous, nil
		}
		if claim {
			for key := range records {
				if created, ok := submissionTime(key); ok && time.Since(created) > submissionRetention {
					delete(records, key)
				}
			}
		}
		records[token] = result
		data, err := json.Marshal(records)
		if err != nil {
			return submission{}, err
		}
		_, err = h.deps.Store.WriteUserFile(view.UserID, submissionFile, data, revision, view.AuthRevision)
		if !errors.Is(err, filestore.ErrConflict) {
			return submission{}, err
		}
	}
	return submission{}, filestore.ErrConflict
}
