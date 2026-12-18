package search

import (
	"context"

	"github.com/jimmitjoo/tjo/events"
)

const reindexBatchSize = 100

// IndexOnEvent registers a queued event listener that keeps driver in sync with
// model state whenever event E is dispatched on d. Because it uses
// events.ListenQueued, indexing runs asynchronously in the job queue and
// respects events.DispatchTx (never indexing rows from a rolled-back transaction).
//
// Events should carry only the model ID, and toDoc should reload the current
// row from the database so retried jobs never resurrect deleted records or
// overwrite newer edits with stale snapshots:
//   - Return (doc, true, nil) to index or update the document.
//   - Return (Document{ID: id}, false, nil) when the row was deleted or became
//     unpublished: IndexOnEvent deletes doc.ID from the index so drafts and
//     deleted records do not stay searchable.
//   - Return (Document{}, false, nil) with an empty ID to ignore the event.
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
		if err != nil {
			return err
		}
		if !ok {
			if doc.ID != "" {
				return driver.Delete(ctx, index, doc.ID)
			}
			return nil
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

// Reindex indexes docs into index in batches of 100 (useful for backfilling
// existing records after enabling search or switching drivers).
func Reindex(ctx context.Context, driver Driver, index string, docs []Document) error {
	if driver == nil {
		return ErrInvalidDocument
	}
	if err := validateIndexName(index); err != nil {
		return err
	}
	for i := 0; i < len(docs); i += reindexBatchSize {
		end := i + reindexBatchSize
		if end > len(docs) {
			end = len(docs)
		}
		if err := driver.Index(ctx, index, docs[i:end]...); err != nil {
			return err
		}
	}
	return nil
}
