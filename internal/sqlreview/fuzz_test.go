package sqlreview

import "testing"

// FuzzReview feeds arbitrary SQL batches to both dialects' reviewers. The
// reviewers are a gate on untrusted operator input: arbitrary text must come
// back as a review result or an error, never as a panic.
func FuzzReview(f *testing.F) {
	f.Add("ALTER TABLE orders ADD COLUMN x INT;")
	f.Add("DROP TABLE users;")
	f.Add("SELECT 1;")
	f.Add("CREATE TABLE t (id INT PRIMARY KEY); INSERT INTO t VALUES (1);")
	f.Fuzz(func(t *testing.T, batch string) {
		if _, err := Review(batch); err != nil {
			return
		}
	})
}

// FuzzReviewPostgres feeds arbitrary SQL batches to the PostgreSQL reviewer,
// which embeds a C-transpiled parser (pg_query) and is therefore the more
// likely panic surface.
func FuzzReviewPostgres(f *testing.F) {
	f.Add("ALTER TABLE orders ADD COLUMN x INT;")
	f.Add("DROP TABLE IF EXISTS users CASCADE;")
	f.Add("SELECT 1;")
	f.Add("DO $$ BEGIN RAISE NOTICE 'x'; END $$;")
	f.Fuzz(func(t *testing.T, batch string) {
		if _, err := ReviewPostgres(batch); err != nil {
			return
		}
	})
}
