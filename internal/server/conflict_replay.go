package server

import (
	"context"
	"fmt"
	"io"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/storage"
)

// The live subscription and reconnect path use the same ordered journal.
// LISTEN wakes the subscriber. A heartbeat also drains the journal to cover
// dropped wakeups, slow subscribers and transient LISTEN disconnects.
type conflictReplay struct {
	db    *storage.DB
	orgID uuid.UUID
	after int64
	allow func(SSEEvent) bool
}

func (s *conflictReplay) start(ctx context.Context, lastID string) ([]byte, error) {
	if s.db == nil {
		return nil, nil
	}
	if lastID != "" {
		if id, err := uuid.Parse(lastID); err == nil {
			pos, found, err := s.db.ConflictNotificationPosition(ctx, s.orgID, id)
			if err != nil {
				return nil, err
			}
			if found {
				s.after = pos
				return nil, nil
			}
		}
	}
	head, err := s.db.ConflictNotificationHead(ctx, s.orgID)
	if err != nil {
		return nil, err
	}
	s.after = head.Position
	// A fresh subscription also needs a cursor if it goes offline before
	// seeing its first alert. Expired or unrecognized cursors force a resync.
	if lastID != "" {
		return fmt.Appendf(nil, "id: %s\nevent: akashi_resync\ndata: {}\n\n", head.EventID), nil
	}
	return fmt.Appendf(nil, "id: %s\n\n", head.EventID), nil
}

func (s *conflictReplay) drain(ctx context.Context, w io.Writer) error {
	if s.db == nil {
		return nil
	}
	const pageSize = 128
	for {
		page, err := s.db.ListConflictNotifications(ctx, s.orgID, s.after, pageSize)
		if err != nil {
			return err
		}
		for _, event := range page {
			ev := SSEEvent{Channel: storage.ChannelConflicts, Payload: event.Payload}
			if s.allow == nil || s.allow(ev) {
				if _, err := fmt.Fprintf(w, "id: %s\n%s", event.EventID, formatSSE(ev.Channel, ev.Payload)); err != nil {
					return fmt.Errorf("write conflict event: %w", err)
				}
			}
			s.after = event.Position
		}
		if len(page) < pageSize {
			return nil
		}
	}
}
