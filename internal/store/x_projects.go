// X publication storage keeps an immutable catalog and independently readable source lists.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/starcat-app/starcat-discovery-api/internal/model"
)

var (
	ErrXProjectRevisionChanged = errors.New("X project revision changed")
	ErrXProjectNotPublished    = errors.New("X project catalog not published")
)

// ensureXProjectSchema is additive for existing discovery volumes. An empty
// table means there has been no verified publication, even after initialization.
func ensureXProjectSchema(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS x_projects_catalog (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			revision INTEGER NOT NULL CHECK (revision > 0),
			body BLOB NOT NULL
		);
		CREATE TABLE IF NOT EXISTS x_projects_sources (
			repo_id INTEGER PRIMARY KEY,
			body BLOB NOT NULL
		);
	`)
	return err
}

// XProjectCatalogJSON reads the only published catalog, already encoded for HTTP.
func (store *SQLiteStore) XProjectCatalogJSON(ctx context.Context) ([]byte, error) {
	var body []byte
	err := store.db.QueryRowContext(ctx, `SELECT body FROM x_projects_catalog WHERE id = 1`).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrXProjectNotPublished
	}
	return body, err
}

// XProjectSourcesJSON checks revision and reads the selected source list in one statement.
func (store *SQLiteStore) XProjectSourcesJSON(ctx context.Context, repoID, expectedRevision int64) ([]byte, error) {
	var revision int64
	var body []byte
	err := store.db.QueryRowContext(ctx, `
		SELECT catalog.revision, source.body FROM x_projects_catalog catalog
		LEFT JOIN x_projects_sources source ON source.repo_id = ?
		WHERE catalog.id = 1
	`, repoID).Scan(&revision, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrXProjectNotPublished
	}
	if err != nil {
		return nil, err
	}
	if revision != expectedRevision {
		return nil, ErrXProjectRevisionChanged
	}
	if body == nil {
		return nil, sql.ErrNoRows
	}
	return body, nil
}

// XProjectPrevious reads a consistent version and the minimum evidence needed to
// revalidate previously published posts that fall out of the timeline window.
func (store *SQLiteStore) XProjectPrevious(ctx context.Context) (int64, []model.XProjectSource, error) {
	transaction, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, nil, err
	}
	defer transaction.Rollback()
	var revision int64
	if err := transaction.QueryRowContext(ctx, `SELECT revision FROM x_projects_catalog WHERE id = 1`).Scan(&revision); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil, nil
		}
		return 0, nil, err
	}
	rows, err := transaction.QueryContext(ctx, `SELECT body FROM x_projects_sources`)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	var sources []model.XProjectSource
	for rows.Next() {
		var body []byte
		if err := rows.Scan(&body); err != nil {
			return 0, nil, err
		}
		var envelope model.Envelope[model.XProjectSources]
		if err := json.Unmarshal(body, &envelope); err != nil {
			return 0, nil, err
		}
		sources = append(sources, envelope.Data.Sources...)
	}
	return revision, sources, rows.Err()
}

// PublishXProjects encodes each response before starting the write transaction.
// The current version and all source lists advance together or stay unchanged.
func (store *SQLiteStore) PublishXProjects(
	ctx context.Context, expectedRevision int64, catalog model.XProjectCatalog,
	sources map[int64][]model.XProjectSource, generatedAt time.Time,
) (int64, error) {
	catalog.XProjectVersion = model.XProjectVersion{
		Revision: expectedRevision + 1, GeneratedAt: generatedAt.UTC(), Complete: true,
	}
	body, err := encodeXProjectBody(catalog)
	if err != nil {
		return 0, err
	}
	bodies := make(map[int64][]byte, len(sources))
	for repoID, entries := range sources {
		source := model.XProjectSources{XProjectVersion: catalog.XProjectVersion, RepoID: repoID, Sources: entries}
		bodies[repoID], err = encodeXProjectBody(source)
		if err != nil {
			return 0, err
		}
	}
	transaction, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer transaction.Rollback()
	result, err := transaction.ExecContext(ctx, `
		INSERT INTO x_projects_catalog (id, revision, body) VALUES (1, ?, ?)
		ON CONFLICT(id) DO UPDATE SET revision = excluded.revision, body = excluded.body
		WHERE x_projects_catalog.revision = ?
	`, catalog.Revision, body, expectedRevision)
	if err != nil {
		return 0, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if count != 1 {
		return 0, ErrXProjectRevisionChanged
	}
	if _, err := transaction.ExecContext(ctx, `DELETE FROM x_projects_sources`); err != nil {
		return 0, err
	}
	for repoID, sourceBody := range bodies {
		if _, err := transaction.ExecContext(ctx, `INSERT INTO x_projects_sources (repo_id, body) VALUES (?, ?)`, repoID, sourceBody); err != nil {
			return 0, err
		}
	}
	return catalog.Revision, transaction.Commit()
}

func encodeXProjectBody[Data any](data Data) ([]byte, error) {
	body, err := json.Marshal(model.Envelope[Data]{SchemaVersion: 1, Data: data})
	if len(body) > model.XProjectMaxBodyBytes {
		return nil, fmt.Errorf("X publication exceeds %d bytes", model.XProjectMaxBodyBytes)
	}
	return body, err
}
