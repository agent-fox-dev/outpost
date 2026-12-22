package delegation

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/tasks"
)

// offerFor offers the work its owner has just created, in tx, to the
// member named by to: the work for them, which waits for their answer.
func offerFor(ctx context.Context, tx *sql.Tx, w work, to string) (Offer, error) {
	receiver, err := member(ctx, tx, "", to)
	if err != nil {
		return Offer{}, err
	}
	if receiver.ID == w.ownerID {
		return Offer{}, refusal(http.StatusBadRequest, MsgOfferSelf)
	}
	return create(ctx, tx, w, receiver.ID, audit.Actor{Kind: audit.ActorMember, ID: w.ownerID})
}

// refused ends in tx what a declined or withdrawn offer leaves of an item
// created for its receiver: the item stays new with its creator.
func refused(ctx context.Context, tx *sql.Tx, o Offer) error {
	if o.Kind != KindItem {
		return nil
	}
	return items.OfferDecided(ctx, tx, o.Ref, false)
}

// archiveRefused archives, with the notice, a task created for the
// receiver of the declined or withdrawn offer o; other work is left as it
// is.
func archiveRefused(ctx context.Context, o Offer, notice string) error {
	if o.Kind != KindTask {
		return nil
	}
	return tasks.ArchiveOffered(ctx, o.Ref, notice)
}

func init() {
	tasks.OfferFor = func(ctx context.Context, tx *sql.Tx, n int64, title, ownerID, to string) error {
		_, err := offerFor(ctx, tx, work{kind: KindTask, ref: n, title: title, ownerID: ownerID}, to)
		return err
	}
	items.OfferFor = func(ctx context.Context, tx *sql.Tx, n int64, title, ownerID, to string) (string, error) {
		o, err := offerFor(ctx, tx, work{kind: KindItem, ref: n, title: title, ownerID: ownerID}, to)
		return o.ID, err
	}
}
