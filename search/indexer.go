package search

import (
	"context"

	"github.com/jimmitjoo/tjo/events"
)

// IndexOnEvent registers a queued event listener that indexes documents into
// driver whenever event E is dispatched on d. Because it uses
// events.ListenQueued, indexing runs asynchronously in the job queue and
// respects events.DispatchTx (never indexing rows from a rolled-back transaction).
//
// If toDoc returns ok == false, the event is ignored (for example, when a
// draft model should not be indexed). name must be unique on d across deploys.
func IndexOnEvent[E any](d *events.Dispatcher, name string, driver Driver, index string, toDoc func(ctx context.Context, e E) (Document, bool, error)) {
	if d == nil {
		panic("search: IndexOnEvent requires a non-nil events.Dispatcher")
	}
	if driver == nil {
		panic("search: IndexOnEvent requires a non-nil Driver")
	}
	if toDoc == nil {
		panic("search: IndexOnEvent requires a non-nil toDoc function")
	}
	if err := validateIndexName(index); err != nil {
		panic(err.Error())
	}
	events.ListenQueued(d, name, func(ctx context.Context, e E) error {
		doc, ok, err := toDoc(ctx, e)
		if err != nil || !ok {
			return err
		}
		return driver.Index(ctx, index, doc)
	})
}

// DeleteOnEvent registers a queued event listener that removes a document ID
// from driver whenever event E is dispatched on d. If toID returns an empty
// string, the event is ignored.
func DeleteOnEvent[E any](d *events.Dispatcher, name string, driver Driver, index string, toID func(ctx context.Context, e E) (string, error)) {
	if d == nil {
		panic("search: DeleteOnEvent requires a non-nil events.Dispatcher")
	}
	if driver == nil {
		panic("search: DeleteOnEvent requires a non-nil Driver")
	}
	if toID == nil {
		panic("search: DeleteOnEvent requires a non-nil toID function")
	}
	if err := validateIndexName(index); err != nil {
		panic(err.Error())
	}
	events.ListenQueued(d, name, func(ctx context.Context, e E) error {
		id, err := toID(ctx, e)
		if err != nil || id == "" {
			return err
		}
		return driver.Delete(ctx, index, id)
	})
}
