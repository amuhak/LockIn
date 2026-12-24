package db

import (
	"fmt"
	"strings"
	"unicode"
)

// maxFTSTerms bounds an FTS5 query built from free text.
const maxFTSTerms = 24

var ftsStopwords = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`a an and are as at be but by for from has have how if in into is it its of on or
		that the their then there these they this to was were what when where which who why will with you your
		not can does did do so than too very just about after before between both each more most other some such
		only own same also any all been being below above during here once under until while would should could
		question answer correct incorrect option options following choose select true false which`) {
		ftsStopwords[w] = true
	}
}

// BuildFTSQuery turns free text (skill names, misconception notes, question stems) into a
// safe FTS5 query. Only letters and digits survive tokenization, every term is emitted as a
// quoted string literal (long terms as prefix matches, so "eigenvalues" and "eigenvalue"
// meet), and terms are OR-ed. FTS5 operators, column filters, parentheses and quotes in
// the input therefore cannot alter or break the query. Earlier parts win when the term cap is
// reached. It returns "" when no usable term remains.
func BuildFTSQuery(parts ...string) string {
	seen := make(map[string]bool)
	var terms []string
	for _, part := range parts {
		for _, tok := range noteTokens(part) {
			tok = ftsStem(tok)
			if len([]rune(tok)) < 2 || ftsStopwords[tok] || seen[tok] {
				continue
			}
			seen[tok] = true
			t := `"` + tok + `"`
			if len([]rune(tok)) >= 4 {
				t += "*"
			}
			terms = append(terms, t)
			if len(terms) >= maxFTSTerms {
				return strings.Join(terms, " OR ")
			}
		}
	}
	return strings.Join(terms, " OR ")
}

// ftsStem drops a plural "s" so singular and plural share a prefix.
func ftsStem(tok string) string {
	r := []rune(tok)
	if len(r) > 4 && r[len(r)-1] == 's' && r[len(r)-2] != 's' && unicode.IsLetter(r[len(r)-2]) {
		return string(r[:len(r)-1])
	}
	return tok
}

// chunkTeaches matches the chunks (sc) that teach a topic.
const chunkTeaches = `sc.id IN (SELECT chunk_id FROM chunk_topics WHERE skill_key = ?)`

// RankChunks returns chunks of enabled, approved sources in roomID that match ftsExpr (from
// BuildFTSQuery), best bm25 first (heading matches weigh 3x content). skillKey and tag, when
// non-empty, restrict by chunk skill and source tag (a tag starting with "!" excludes that tag).
// At most limit rows are returned.
func (d *DB) RankChunks(roomID, ftsExpr, skillKey, tag string, limit int) ([]SourceChunkRow, error) {
	if strings.TrimSpace(ftsExpr) == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}
	q := `
		SELECT sc.id, sc.source_id, sc.room_id, COALESCE(sc.skill_key, ''),
		       COALESCE(sc.page_ref, ''), COALESCE(sc.heading, ''), sc.content
		FROM source_chunks_fts fts
		JOIN source_chunks sc ON sc.id = fts.rowid
		JOIN sources s ON s.id = sc.source_id
		WHERE source_chunks_fts MATCH ?
		  AND sc.room_id = ?
		  AND s.enabled = 1
		  AND s.approved = 1`
	args := []any{ftsExpr, roomID}
	if skillKey != "" {
		q += ` AND ` + chunkTeaches
		args = append(args, skillKey)
	}
	if strings.HasPrefix(tag, "!") {
		q += ` AND s.tag != ?`
		args = append(args, tag[1:])
	} else if tag != "" {
		q += ` AND s.tag = ?`
		args = append(args, tag)
	}
	q += ` ORDER BY bm25(source_chunks_fts, 0.0, 3.0, 1.0) ASC, sc.id ASC LIMIT ?`
	args = append(args, limit)

	rows, err := d.sql.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("db.RankChunks: %w", err)
	}
	defer rows.Close()
	return scanSourceChunkRows(rows, "db.RankChunks")
}
