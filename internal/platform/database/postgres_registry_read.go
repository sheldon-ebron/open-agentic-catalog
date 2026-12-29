package database

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/publication"
)

func (p *PostgresRepository) ReadRegistryPage(ctx context.Context, tenant, host string, input publication.RegistryRead) (publication.RegistryPage, error) {
	return withTenantRead(ctx, p.pool, tenant, func(tx pgx.Tx) (publication.RegistryPage, error) {
		var page publication.RegistryPage
		err := tx.QueryRow(ctx, `SELECT id::text,activated_at FROM publication_snapshots WHERE tenant_id=$1 AND host=$2 AND document_family='mcp_registry' AND state='active'`, tenant, host).Scan(&page.SnapshotID, &page.ActivatedAt)
		if err != nil {
			return publication.RegistryPage{}, translateError("read active Registry generation", err)
		}
		if input.SnapshotID != "" && (page.SnapshotID != input.SnapshotID || !page.ActivatedAt.Equal(input.ActivatedAt)) {
			return publication.RegistryPage{}, catalog.E(catalog.CodeConflict, "Registry publication changed")
		}
		// The full retained JSONB remains inside PostgreSQL. Select at most one
		// extra matching name and compute the conservative page budget before
		// transferring any bytes. Rows outside the page carry no definition.
		rows, err := tx.Query(ctx, `
			WITH matches AS MATERIALIZED (
				SELECT item->>'name' AS name,item->>'definition' AS encoded
				FROM publication_snapshots s
				CROSS JOIN LATERAL jsonb_array_elements(s.document->'members') AS item
				WHERE s.tenant_id=$1 AND s.host=$2 AND s.id=$3 AND s.document_family='mcp_registry' AND s.state='active'
				  AND (item->>'name') COLLATE "C" > $4 AND ($5='' OR item->>'name'=$5)
				  AND ($6='' OR item->>'version'=$6) AND ($7='' OR strpos(lower((item->>'name') COLLATE "C"),$7)>0)
				ORDER BY (item->>'name') COLLATE "C" LIMIT $8::integer+1
			), sized AS (
				SELECT name,encoded,row_number() OVER name_order AS position,
				  sum((octet_length(encoded)/4)*3+32) OVER name_order AS page_bytes
				FROM matches WINDOW name_order AS (ORDER BY name COLLATE "C" ROWS UNBOUNDED PRECEDING)
			)
			SELECT name, CASE WHEN position <= $8 AND page_bytes <= $9 THEN decode(encoded,'base64') END
			FROM sized ORDER BY position`, tenant, host, page.SnapshotID, input.After, input.Name, input.Version, input.Search, input.Limit, publication.RegistryPageByteLimit-publication.RegistryPageEnvelopeBudget)
		if err != nil {
			return publication.RegistryPage{}, translateError("select Registry page", err)
		}
		defer rows.Close()
		for rows.Next() {
			var definition publication.RegistryPublicDefinition
			if err = rows.Scan(&definition.Name, &definition.Definition); err != nil {
				return publication.RegistryPage{}, translateError("scan Registry definition", err)
			}
			if definition.Definition == nil {
				page.More = true
				continue
			}
			page.Members = append(page.Members, definition)
		}
		if err := rows.Err(); err != nil {
			return publication.RegistryPage{}, translateError("read Registry page", err)
		}
		if page.More && len(page.Members) == 0 {
			return publication.RegistryPage{}, catalog.E(catalog.CodeInternal, "Registry page cannot fit its first definition")
		}
		return page, nil
	})
}
