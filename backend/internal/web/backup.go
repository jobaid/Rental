package web

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Backup = one zip: manifest.json + db/<table>.csv (COPY) + files/<upload path>.
// Pure Go via COPY, so the server needs no pg_dump.

const backupApp = "rentalsoftware-backup"

type backupTable struct {
	Name    string   `json:"name"`
	Columns []string `json:"columns"`
}

type backupManifest struct {
	App       string        `json:"app"`
	Version   int           `json:"version"`
	CreatedAt time.Time     `json:"createdAt"`
	Migration string        `json:"migration"`
	Tables    []backupTable `json:"tables"` // parents before children
}

// longRequest lifts the server-wide 60s/120s timeouts for one request: big
// backups take minutes to stream. Work continues even if the 60s middleware
// deadline passes, so a restore is never cut off halfway.
func longRequest(w http.ResponseWriter, r *http.Request) context.Context {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
	return context.WithoutCancel(r.Context())
}

func canBackup(s Session) bool {
	return s.Role == "company_owner" || s.Role == "platform_owner"
}

func (h *Handler) BackupPage(w http.ResponseWriter, r *http.Request) {
	s, _ := From(r)
	if !canBackup(s) {
		http.Redirect(w, r, "/admin?err=Only+the+company+owner+can+manage+backups", http.StatusSeeOther)
		return
	}
	h.render(w, r, "admin/backup.html", "Backup & restore", "settings", map[string]any{
		"Flash": r.URL.Query().Get("flash"),
		"Err":   r.URL.Query().Get("err"),
	})
}

// BackupDownload streams the zip straight to the browser.
func (h *Handler) BackupDownload(w http.ResponseWriter, r *http.Request) {
	s, _ := From(r)
	if !canBackup(s) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	ctx := longRequest(w, r)
	// One snapshot so every table is from the same moment.
	tx, err := h.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	defer tx.Rollback(ctx)

	m, err := backupSchema(ctx, tx)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}

	name := "rental-backup-" + time.Now().Format("2006-01-02-1504") + ".zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")

	zw := zip.NewWriter(w)
	err = func() error {
		mw, err := zw.Create("manifest.json")
		if err != nil {
			return err
		}
		enc := json.NewEncoder(mw)
		enc.SetIndent("", "  ")
		if err := enc.Encode(m); err != nil {
			return err
		}
		for _, t := range m.Tables {
			fw, err := zw.Create("db/" + t.Name + ".csv")
			if err != nil {
				return err
			}
			sql := fmt.Sprintf("COPY %s (%s) TO STDOUT WITH (FORMAT csv)", pgx.Identifier{t.Name}.Sanitize(), quoteCols(t.Columns))
			if _, err := tx.Conn().PgConn().CopyTo(ctx, fw, sql); err != nil {
				return fmt.Errorf("table %s: %w", t.Name, err)
			}
		}
		return h.zipUploads(zw)
	}()
	if err == nil {
		err = zw.Close()
	}
	if err != nil {
		// Headers are already sent; the truncated zip will fail to open, which is the signal.
		log.Printf("backup download: %v", err)
	}
}

func (h *Handler) zipUploads(zw *zip.Writer) error {
	base := h.Store.BaseDir
	return filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(base, p)
		if err != nil {
			return err
		}
		fw, err := zw.CreateHeader(&zip.FileHeader{Name: "files/" + filepath.ToSlash(rel), Method: zip.Store}) // photos/PDFs are already compressed
		if err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(fw, f)
		return err
	})
}

// BackupRestore replaces all data with the uploaded backup. DB part is one
// transaction: any error rolls back and nothing changes.
func (h *Handler) BackupRestore(w http.ResponseWriter, r *http.Request) {
	s, _ := From(r)
	if !canBackup(s) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	fail := func(msg string) {
		http.Redirect(w, r, "/admin/settings/backup?err="+url.QueryEscape(msg), http.StatusSeeOther)
	}
	ctx := longRequest(w, r)
	r.Body = http.MaxBytesReader(w, r.Body, 4<<30)
	if err := r.ParseMultipartForm(32 << 20); err != nil { // bigger uploads spill to temp files
		fail("Upload failed: " + err.Error())
		return
	}
	defer r.MultipartForm.RemoveAll()
	if strings.TrimSpace(r.FormValue("confirm")) != "RESTORE" {
		fail("Type RESTORE to confirm.")
		return
	}
	f, fh, err := r.FormFile("backup")
	if err != nil {
		fail("Choose a backup .zip file.")
		return
	}
	defer f.Close()
	zr, err := zip.NewReader(f, fh.Size)
	if err != nil {
		fail("That file is not a valid backup zip.")
		return
	}

	m, files, err := readBackup(zr)
	if err != nil {
		fail(err.Error())
		return
	}
	if err := h.restoreDB(ctx, m, files); err != nil {
		log.Printf("backup restore: %v", err)
		fail("Restore failed, nothing was changed: " + err.Error())
		return
	}
	n, err := h.restoreUploads(zr)
	if err != nil {
		log.Printf("backup restore files: %v", err)
		fail(fmt.Sprintf("Database restored, but copying files stopped after %d files: %v", n, err))
		return
	}
	http.Redirect(w, r, "/admin/settings/backup?flash="+url.QueryEscape(
		fmt.Sprintf("Restored backup from %s (%d tables, %d files).", m.CreatedAt.Local().Format("Jan 2, 2006 3:04 PM"), len(m.Tables), n)),
		http.StatusSeeOther)
}

func readBackup(zr *zip.Reader) (backupManifest, map[string]*zip.File, error) {
	var m backupManifest
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		files[f.Name] = f
	}
	mf, ok := files["manifest.json"]
	if !ok {
		return m, nil, errors.New("This zip has no manifest.json, so it is not a backup from this software.")
	}
	rc, err := mf.Open()
	if err != nil {
		return m, nil, err
	}
	defer rc.Close()
	if err := json.NewDecoder(rc).Decode(&m); err != nil || m.App != backupApp {
		return m, nil, errors.New("This zip is not a backup from this software.")
	}
	for _, t := range m.Tables {
		if _, ok := files["db/"+t.Name+".csv"]; !ok {
			return m, nil, fmt.Errorf("Backup is incomplete: missing table %s.", t.Name)
		}
	}
	return m, files, nil
}

func (h *Handler) restoreDB(ctx context.Context, m backupManifest, files map[string]*zip.File) error {
	tx, err := h.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	cur, err := latestMigration(ctx, tx)
	if err != nil {
		return err
	}
	if m.Migration > cur {
		return fmt.Errorf("backup is from a newer software version (%s > %s); update the server first", m.Migration, cur)
	}

	names := make([]string, len(m.Tables))
	for i, t := range m.Tables {
		names[i] = pgx.Identifier{t.Name}.Sanitize()
	}
	if len(names) > 0 {
		if _, err := tx.Exec(ctx, "TRUNCATE "+strings.Join(names, ", ")+" RESTART IDENTITY CASCADE"); err != nil {
			return err
		}
	}
	// App triggers (e.g. reservation status log) would add rows the backup
	// already has. USER keeps FK checks on; re-enabled before commit, and a
	// rollback undoes the ALTER too.
	for _, n := range names {
		if _, err := tx.Exec(ctx, "ALTER TABLE "+n+" DISABLE TRIGGER USER"); err != nil {
			return err
		}
	}
	for _, t := range m.Tables {
		rc, err := files["db/"+t.Name+".csv"].Open()
		if err != nil {
			return err
		}
		sql := fmt.Sprintf("COPY %s (%s) FROM STDIN WITH (FORMAT csv)", pgx.Identifier{t.Name}.Sanitize(), quoteCols(t.Columns))
		_, err = tx.Conn().PgConn().CopyFrom(ctx, rc, sql)
		rc.Close()
		if err != nil {
			return fmt.Errorf("table %s: %w", t.Name, err)
		}
	}
	// Serial ids continue after the restored rows.
	rows, err := tx.Query(ctx, `
		SELECT table_name, column_name, pg_get_serial_sequence(quote_ident(table_name), column_name)
		FROM information_schema.columns
		WHERE table_schema = 'public' AND pg_get_serial_sequence(quote_ident(table_name), column_name) IS NOT NULL`)
	if err != nil {
		return err
	}
	type seq struct{ t, c, s string }
	var seqs []seq
	for rows.Next() {
		var x seq
		if err := rows.Scan(&x.t, &x.c, &x.s); err != nil {
			rows.Close()
			return err
		}
		seqs = append(seqs, x)
	}
	rows.Close()
	for _, x := range seqs {
		q := fmt.Sprintf("SELECT setval($1, COALESCE((SELECT MAX(%s) FROM %s), 0) + 1, false)",
			pgx.Identifier{x.c}.Sanitize(), pgx.Identifier{x.t}.Sanitize())
		if _, err := tx.Exec(ctx, q, x.s); err != nil {
			return err
		}
	}
	for _, n := range names {
		if _, err := tx.Exec(ctx, "ALTER TABLE "+n+" ENABLE TRIGGER USER"); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (h *Handler) restoreUploads(zr *zip.Reader) (int, error) {
	n := 0
	for _, f := range zr.File {
		rel, ok := strings.CutPrefix(f.Name, "files/")
		if !ok || rel == "" || strings.HasSuffix(rel, "/") {
			continue
		}
		dst, err := h.Store.AbsPath(rel) // rejects ../ escapes
		if err != nil {
			return n, err
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return n, err
		}
		if err := extractTo(f, dst); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

func extractTo(f *zip.File, dst string) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, rc); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// backupSchema lists every app table (not schema_migrations) with its
// writable columns, ordered so foreign-key parents come first.
func backupSchema(ctx context.Context, q pgx.Tx) (backupManifest, error) {
	m := backupManifest{App: backupApp, Version: 1, CreatedAt: time.Now().UTC()}
	var err error
	if m.Migration, err = latestMigration(ctx, q); err != nil {
		return m, err
	}
	rows, err := q.Query(ctx, `
		SELECT c.table_name, c.column_name
		FROM information_schema.columns c
		JOIN information_schema.tables t ON t.table_schema = c.table_schema AND t.table_name = c.table_name
		WHERE c.table_schema = 'public' AND t.table_type = 'BASE TABLE'
		  AND c.table_name <> 'schema_migrations' AND c.is_generated = 'NEVER'
		ORDER BY c.table_name, c.ordinal_position`)
	if err != nil {
		return m, err
	}
	cols := map[string][]string{}
	var names []string
	for rows.Next() {
		var t, c string
		if err := rows.Scan(&t, &c); err != nil {
			rows.Close()
			return m, err
		}
		if _, seen := cols[t]; !seen {
			names = append(names, t)
		}
		cols[t] = append(cols[t], c)
	}
	rows.Close()

	rows, err = q.Query(ctx, `
		SELECT DISTINCT cl.relname, pl.relname
		FROM pg_constraint k
		JOIN pg_class cl ON cl.oid = k.conrelid
		JOIN pg_class pl ON pl.oid = k.confrelid
		WHERE k.contype = 'f' AND k.connamespace = 'public'::regnamespace`)
	if err != nil {
		return m, err
	}
	deps := map[string][]string{}
	for rows.Next() {
		var child, parent string
		if err := rows.Scan(&child, &parent); err != nil {
			rows.Close()
			return m, err
		}
		deps[child] = append(deps[child], parent)
	}
	rows.Close()

	for _, t := range parentsFirst(names, deps) {
		m.Tables = append(m.Tables, backupTable{Name: t, Columns: cols[t]})
	}
	return m, nil
}

// parentsFirst orders tables so each comes after the tables it references.
// ponytail: FK cycles between tables fall back to name order; add deferred constraints if the schema ever gets one.
func parentsFirst(names []string, deps map[string][]string) []string {
	done := map[string]bool{}
	var out []string
	for len(out) < len(names) {
		progress := false
		for _, t := range names {
			if done[t] {
				continue
			}
			ready := true
			for _, p := range deps[t] {
				if p != t && !done[p] && slices.Contains(names, p) {
					ready = false
					break
				}
			}
			if ready {
				done[t] = true
				out = append(out, t)
				progress = true
			}
		}
		if !progress {
			for _, t := range names {
				if !done[t] {
					done[t] = true
					out = append(out, t)
				}
			}
		}
	}
	return out
}

func latestMigration(ctx context.Context, q pgx.Tx) (string, error) {
	var v string
	err := q.QueryRow(ctx, `SELECT COALESCE(MAX(version), '') FROM schema_migrations`).Scan(&v)
	return v, err
}

func quoteCols(cols []string) string {
	q := make([]string, len(cols))
	for i, c := range cols {
		q[i] = pgx.Identifier{c}.Sanitize()
	}
	return strings.Join(q, ", ")
}
