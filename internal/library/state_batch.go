package library

import (
	"context"
	"encoding/json"

	"bookroom/internal/store/db"
)

const stateBatchChunk = 500

type bookGroupBatchItem struct {
	BookHash  string  `json:"book_hash"`
	GroupID   *string `json:"group_id"`
	GroupName *string `json:"group_name"`
	Clock     int64   `json:"clock"`
}

type bookStatusBatchItem struct {
	BookHash      string  `json:"book_hash"`
	ReadingStatus *string `json:"reading_status"`
	Clock         int64   `json:"clock"`
}

type siblingStateBatchItem struct {
	BookHash               string  `json:"book_hash"`
	GroupID                *string `json:"group_id"`
	GroupName              *string `json:"group_name"`
	GroupUpdatedAt         *int64  `json:"group_updated_at"`
	ReadingStatus          *string `json:"reading_status"`
	ReadingStatusUpdatedAt *int64  `json:"reading_status_updated_at"`
}

type userWorkStateBatchItem struct {
	WorkID                 string  `json:"work_id"`
	GroupName              string  `json:"group_name"`
	GroupUpdatedAt         int64   `json:"group_updated_at"`
	ReadingStatus          string  `json:"reading_status"`
	ReadingStatusUpdatedAt int64   `json:"reading_status_updated_at"`
	Progress               *string `json:"progress"`
	ProgressBookHash       *string `json:"progress_book_hash"`
	LastReadAt             *int64  `json:"last_read_at"`
	UpdatedAt              int64   `json:"updated_at"`
}

func marshalBatchMap[T any](items []T, key func(T) string) (string, error) {
	m := make(map[string]T, len(items))
	for _, item := range items {
		m[key(item)] = item
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func batchSetBookGroup(ctx context.Context, q *db.Queries, userID string, items []bookGroupBatchItem, syncedAt int64) error {
	for start := 0; start < len(items); start += stateBatchChunk {
		end := min(start+stateBatchChunk, len(items))
		payload, err := marshalBatchMap(items[start:end], func(i bookGroupBatchItem) string { return i.BookHash })
		if err != nil {
			return err
		}
		if err := q.BatchSetBookGroup(ctx, db.BatchSetBookGroupParams{
			Items:    payload,
			SyncedAt: syncedAt,
			UserID:   userID,
		}); err != nil {
			return err
		}
	}
	return nil
}

func batchSetBookReadingStatus(ctx context.Context, q *db.Queries, userID string, items []bookStatusBatchItem, syncedAt int64) error {
	for start := 0; start < len(items); start += stateBatchChunk {
		end := min(start+stateBatchChunk, len(items))
		payload, err := marshalBatchMap(items[start:end], func(i bookStatusBatchItem) string { return i.BookHash })
		if err != nil {
			return err
		}
		if err := q.BatchSetBookReadingStatus(ctx, db.BatchSetBookReadingStatusParams{
			Items:    payload,
			SyncedAt: syncedAt,
			UserID:   userID,
		}); err != nil {
			return err
		}
	}
	return nil
}

func batchSyncSiblingStates(ctx context.Context, q *db.Queries, userID string, items []siblingStateBatchItem, syncedAt int64) error {
	for start := 0; start < len(items); start += stateBatchChunk {
		end := min(start+stateBatchChunk, len(items))
		payload, err := marshalBatchMap(items[start:end], func(i siblingStateBatchItem) string { return i.BookHash })
		if err != nil {
			return err
		}
		if err := q.BatchSyncSiblingBookStates(ctx, db.BatchSyncSiblingBookStatesParams{
			Items:    payload,
			SyncedAt: syncedAt,
			UserID:   userID,
		}); err != nil {
			return err
		}
	}
	return nil
}

func batchUpsertUserWorkStates(ctx context.Context, q *db.Queries, userID string, items []userWorkStateBatchItem) error {
	for start := 0; start < len(items); start += stateBatchChunk {
		end := min(start+stateBatchChunk, len(items))
		payload, err := json.Marshal(items[start:end])
		if err != nil {
			return err
		}
		if err := q.BatchUpsertUserWorkStates(ctx, db.BatchUpsertUserWorkStatesParams{
			UserID: userID,
			Items:  string(payload),
		}); err != nil {
			return err
		}
	}
	return nil
}

func batchDeleteUserWorkStates(ctx context.Context, q *db.Queries, userID string, workIDs []string) error {
	for start := 0; start < len(workIDs); start += stateBatchChunk {
		end := min(start+stateBatchChunk, len(workIDs))
		if err := q.DeleteUserWorkStatesByWorks(ctx, db.DeleteUserWorkStatesByWorksParams{
			UserID:  userID,
			WorkIds: workIDs[start:end],
		}); err != nil {
			return err
		}
	}
	return nil
}
