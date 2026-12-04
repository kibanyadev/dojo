package catalogload

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/kibanyadev/dojo/internal/catalog"
)

// examItemRow is one exam_items row.
type examItemRow struct {
	Code, Kind, Part, Title string
	Position                int
}

// examDefRow is one exam_defs row and its items; Parts is the JSON of [{code, title}].
type examDefRow struct {
	Role      string
	DurationS int
	PauseS    int
	PassItems int
	TestOut   bool
	Parts     string
	Items     []examItemRow
}

// examVariantRow is one exam_variants row; Parts, Rubrics and Defend are JSON.
type examVariantRow struct {
	ID, Role string
	Parts    string
	Rubrics  string
	Defend   string
	Bundle   *catalog.Bundle
}

// examRows turns every exam of the catalog into its rows. build makes a variant's bundle.
func examRows(cat *catalog.Catalog, build func(id string) (*catalog.Bundle, error)) ([]examDefRow, []examVariantRow, error) {
	var defs []examDefRow
	var variants []examVariantRow
	for _, e := range cat.Exams {
		type part struct {
			Code  string `json:"code"`
			Title string `json:"title"`
		}
		parts := make([]part, len(e.Parts))
		for i, p := range e.Parts {
			parts[i] = part{p.Code, p.Title}
		}
		pj, err := json.Marshal(parts)
		if err != nil {
			return nil, nil, err
		}
		d := examDefRow{Role: e.Role, DurationS: e.DurationS(), PauseS: e.PauseS(), PassItems: e.PassItems, TestOut: e.TestOut, Parts: string(pj)}
		for i, it := range e.Items {
			d.Items = append(d.Items, examItemRow{it.Code, it.Kind, it.Part, it.Title, i + 1})
		}
		defs = append(defs, d)
		for _, v := range e.Variants {
			b, err := build(v.ID)
			if err != nil {
				return nil, nil, err
			}
			row := examVariantRow{ID: v.ID, Role: e.Role, Bundle: b}
			for _, f := range []struct {
				dst *string
				src any
			}{{&row.Parts, v.Parts}, {&row.Rubrics, v.Rubrics}, {&row.Defend, v.Defend}} {
				if m, ok := f.src.(map[string][]catalog.ExamCriterion); ok && m == nil {
					f.src = map[string][]catalog.ExamCriterion{} // a machine-only exam has no rubrics: {}, not null
				}
				j, err := json.Marshal(f.src)
				if err != nil {
					return nil, nil, fmt.Errorf("variant %s: %w", v.ID, err)
				}
				*f.dst = string(j)
			}
			variants = append(variants, row)
		}
	}
	return defs, variants, nil
}

// writeExams upserts the exam tables in tx and retires the variants the load no longer lists (R49). It
// deletes no variant row and, with the rest of the load, no object under exams/ (R67). Exams the catalog
// dropped lose their def and items; their variants stay, retired. It returns how many variants it retired.
func writeExams(ctx context.Context, tx pgx.Tx, org, version string, defs []examDefRow, variants []examVariantRow) (int, error) {
	roles := make([]string, len(defs))
	for i, d := range defs {
		roles[i] = d.Role
		if _, err := tx.Exec(ctx, `INSERT INTO exam_defs (org_id, role_id, catalog_version, duration_s, pause_s, pass_items, test_out, parts)
			VALUES ($1, (SELECT id FROM roles WHERE slug = $2::text), $3, $4, $5, $6, $7, $8::text::jsonb)
			ON CONFLICT (role_id) DO UPDATE SET catalog_version = EXCLUDED.catalog_version, duration_s = EXCLUDED.duration_s,
				pause_s = EXCLUDED.pause_s, pass_items = EXCLUDED.pass_items, test_out = EXCLUDED.test_out,
				parts = EXCLUDED.parts, updated_at = now()`,
			org, d.Role, version, d.DurationS, d.PauseS, d.PassItems, d.TestOut, d.Parts); err != nil {
			return 0, fmt.Errorf("upsert exam_defs %s: %w", d.Role, err)
		}
		codes := make([]string, len(d.Items))
		for j, it := range d.Items {
			codes[j] = it.Code
			if _, err := tx.Exec(ctx, `INSERT INTO exam_items (org_id, role_id, code, kind, part, title, position)
				VALUES ($1, (SELECT id FROM roles WHERE slug = $2::text), $3, $4, $5, $6, $7)
				ON CONFLICT (role_id, code) DO UPDATE SET kind = EXCLUDED.kind, part = EXCLUDED.part,
					title = EXCLUDED.title, position = EXCLUDED.position, updated_at = now()`,
				org, d.Role, it.Code, it.Kind, it.Part, it.Title, it.Position); err != nil {
				return 0, fmt.Errorf("upsert exam_items %s/%s: %w", d.Role, it.Code, err)
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM exam_items WHERE role_id = (SELECT id FROM roles WHERE slug = $1::text)
			AND NOT (code = ANY($2))`, d.Role, codes); err != nil {
			return 0, fmt.Errorf("delete exam_items %s: %w", d.Role, err)
		}
	}
	// The items go with their def (cascade).
	if _, err := tx.Exec(ctx, `DELETE FROM exam_defs d USING roles r WHERE r.id = d.role_id AND NOT (r.slug = ANY($1))`, roles); err != nil {
		return 0, fmt.Errorf("delete exam_defs: %w", err)
	}

	ids := make([]string, len(variants))
	for i, v := range variants {
		ids[i] = v.ID
		b := v.Bundle
		if _, err := tx.Exec(ctx, `INSERT INTO exam_variants (id, org_id, role_id, catalog_version, parts, rubrics, defend,
				bundle_key, bundle_sha256, bundle_bytes, retired_at)
			VALUES ($1, $2, (SELECT id FROM roles WHERE slug = $3::text), $4, $5::text::jsonb, $6::text::jsonb, $7::text::jsonb, $8, $9, $10, NULL)
			ON CONFLICT (id) DO UPDATE SET role_id = EXCLUDED.role_id, catalog_version = EXCLUDED.catalog_version,
				parts = EXCLUDED.parts, rubrics = EXCLUDED.rubrics, defend = EXCLUDED.defend, bundle_key = EXCLUDED.bundle_key,
				bundle_sha256 = EXCLUDED.bundle_sha256, bundle_bytes = EXCLUDED.bundle_bytes, retired_at = NULL, updated_at = now()`,
			v.ID, org, v.Role, version, v.Parts, v.Rubrics, v.Defend, b.Key(), b.SHA256, len(b.Data)); err != nil {
			return 0, fmt.Errorf("upsert exam_variants %s: %w", v.ID, err)
		}
	}
	tag, err := tx.Exec(ctx, `UPDATE exam_variants SET retired_at = now(), updated_at = now()
		WHERE retired_at IS NULL AND NOT (id = ANY($1))`, ids)
	if err != nil {
		return 0, fmt.Errorf("retire exam_variants: %w", err)
	}
	return int(tag.RowsAffected()), nil
}
