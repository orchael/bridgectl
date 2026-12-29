package bridge

import (
	"context"
	"encoding/json"
	"io"
	"strconv"
	"time"

	bolt "go.etcd.io/bbolt"
)

// Only ServeCompletionLink can set the receipt, after authenticating the
// exact, in-order Bridge frame. Never derive authority from the request.
type journalAuthority struct {
	link    *journalLink
	binding CompletionBinding
	receipt linkMessage
}

func (a *journalAuthority) Current(ctx context.Context, b CompletionBinding, g uint64) bool {
	return b == a.binding && g == a.link.scope.Generation && a.link.valid(ctx)
}
func (a *journalAuthority) Receipt(ctx context.Context, b CompletionBinding, g uint64, r CompletionReference, p CompletionPhase) bool {
	return a.Current(ctx, b, g) && a.receipt.Ref == linkRef(r) && a.receipt.Op == string(p)
}

// ServeCompletionLink owns one authenticated, independently negotiated
// substream. The caller fences the transport and cancels on disconnect or
// revocation. No daemon capability or listener is enabled here.
func (store *BoltSessionStore) ServeCompletionLink(parent context.Context, conn io.ReadWriteCloser, b CompletionBinding, gen uint64, key [32]byte, current func(context.Context, CompletionBinding, uint64) bool) error {
	if conn == nil || current == nil {
		return errLink
	}
	ctx, cancel := context.WithDeadline(parent, time.Unix(b.ExpiresUnix, 0))
	defer cancel()
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	l := &journalLink{conn: conn, key: key, scope: linkScope{b.Organization, b.Installation, b.Actor, b.Subject, b.Epoch, b.Session, b.Turn, b.Task, b.Prompt, b.Run, b.After, b.ExpiresUnix, gen}, current: func(ctx context.Context, _ linkScope) bool { return current(ctx, b, gen) }}
	a := &journalAuthority{link: l, binding: b}
	if !b.valid() || !l.valid(ctx) {
		return errLink
	}
	hello, err := l.receive(ctx, "bridge")
	if err != nil || hello.Op != "open" || hello.After != 0 || len(hello.Data) != 0 {
		return errLink
	}
	stream, err := store.OpenCompletionStream(ctx, b, gen, a)
	if err != nil {
		return errLink
	}
	ref := CompletionReference(hello.Ref)
	if ref == (CompletionReference{}) {
		ref, err = stream.Wait(ctx)
		if err != nil {
			return errLink
		}
	} else if ref.Session != b.Session || !commitUUID(ref.Event) || ref.Sequence <= b.After {
		return errLink
	}
	// A retained accepted row may resume only to retry the final receipt.
	if err := store.db.View(func(tx *bolt.Tx) error {
		r, err := stream.state(tx)
		if err != nil || r.Ref != ref {
			return errLink
		}
		return nil
	}); err != nil {
		return errLink
	}
	if l.send(ctx, "owner", linkMessage{Op: "reference", Ref: linkRef(ref)}) != nil {
		return errLink
	}
	for {
		q, err := l.receive(ctx, "bridge")
		if err != nil || q.Ref != linkRef(ref) || len(q.Data) != 0 || (q.Op != "proof" && q.After != 0) {
			return errLink
		}
		reply := q
		switch q.Op {
		case "result":
			r, err := stream.Result(ctx, ref)
			if err != nil {
				return errLink
			}
			reply.Data, err = json.Marshal(map[string]any{"sessionId": r.SessionID, "turnId": r.TurnID, "taskId": r.TaskID, "promptId": r.PromptID, "status": r.Status, "gap": r.Gap, "lastSequence": strconv.FormatUint(r.LastSequence, 10)})
			if err != nil {
				return errLink
			}
		case "proof":
			page, err := stream.Proof(ctx, ref, q.After)
			if err != nil {
				return errLink
			}
			type entry struct {
				AgentEvent
				Sequence uint64 `json:"sequence,string"`
			}
			rows := make([]entry, 0, len(page.Events))
			for _, e := range page.Events {
				rows = append(rows, entry{e, e.Sequence})
			}
			reply.Data, err = json.Marshal(map[string]any{"events": rows, "gap": page.Gap, "nextSequence": strconv.FormatUint(page.NextSequence, 10), "lastSequence": strconv.FormatUint(page.LastSequence, 10)})
			if err != nil {
				return errLink
			}
		case "pending", "accepted":
			a.receipt = q
			err = stream.Acknowledge(ctx, ref, CompletionPhase(q.Op))
			a.receipt = linkMessage{}
			if err != nil {
				return errLink
			}
		default:
			return errLink
		}
		if l.send(ctx, "owner", reply) != nil {
			return errLink
		}
		if q.Op == "accepted" {
			return nil
		}
	}
}

// RevokeCompletionBinding is for an authoritative grant-revocation event,
// independent of transport lifetime. Never use it for transient disconnects.
// The immutable epoch fences replacement grants even across reconnects.
func (store *BoltSessionStore) RevokeCompletionBinding(b CompletionBinding) error {
	return store.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(commitBucket)
		r, err := readCommit(bucket)
		if err != nil || r.Binding != b {
			return ErrCompletionDenied
		}
		r.Revoked = true
		tx.OnCommit(store.commits.notify)
		return saveCommit(bucket, r)
	})
}
