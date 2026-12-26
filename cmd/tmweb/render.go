package main

import (
	"embed"
	"fmt"
	"html/template"
	"io/fs"
	"math"
	"net/http"
	"strconv"
	"time"
)

// templatesFS holds the html templates rendered by tmweb. We embed at compile
// time so the binary is fully self-contained — no separate asset deployment.
//
//go:embed templates/*.html
var templatesFS embed.FS

// staticFS holds the css + vendored htmx.min.js served at /static/. Same
// rationale as templatesFS: embed everything into the binary.
//
//go:embed static
var staticFS embed.FS

// funcMap is the set of helper funcs available to all templates. Keep small
// and additive — every entry expands the template surface area.
var funcMap = template.FuncMap{
	"ago": humanAgo,
	"iso": isoUTC,
}

// renderer holds the parsed templates tmweb serves. layout is the full
// page shell rendered for GET /; rows is the table-rows fragment swapped in
// by htmx after each search; confirm is the modal fragment swapped into the
// #modal portal div by the enqueue-confirm flow.
type renderer struct {
	disk          *template.Template // header disk-space bar fragment
	layout        *template.Template
	rows          *template.Template
	pagination    *template.Template
	confirm       *template.Template
	confirmNoRule *template.Template
	importModal   *template.Template
	// enqueueFormRow is the small fragment GET /api/enqueue-classify returns
	// to outerHTML-swap the .form-row-block inside the open modal when the
	// user clicks the ✨ claude icon.
	enqueueFormRow *template.Template
	// torrentMeta renders the metadata dl. Same handle is used for the
	// initial modal render (no OOB attribute) and for the OOB swap fragment
	// the classify endpoint emits after parsing the torrent (OOB=true → the
	// dl carries hx-swap-oob="true" so htmx replaces the modal's dl in
	// place).
	torrentMeta *template.Template
}

// newRenderer parses the embedded templates and returns a ready-to-execute
// renderer. Returns an error if any template fails to parse so main can fail
// fast at startup rather than at first request.
func newRenderer() (*renderer, error) {
	layout, err := template.New("layout.html").Funcs(funcMap).ParseFS(templatesFS, "templates/layout.html")
	if err != nil {
		return nil, fmt.Errorf("parse layout: %w", err)
	}
	rows, err := template.New("_rows.html").Funcs(funcMap).ParseFS(templatesFS, "templates/_rows.html")
	if err != nil {
		return nil, fmt.Errorf("parse rows: %w", err)
	}
	pagination, err := template.New("_pagination.html").Funcs(funcMap).ParseFS(templatesFS, "templates/_pagination.html")
	if err != nil {
		return nil, fmt.Errorf("parse pagination: %w", err)
	}
	// Both modal templates embed _enqueue_progress.html (the in-flight
	// shimmer + step list). The no-rule modal additionally embeds
	// _enqueue_form.html → _enqueue_form_row.html for the save_dir +
	// claude-icon block. The classify endpoint renders just the row partial
	// for an outerHTML swap, so it gets its own template handle.
	confirm, err := template.New("_confirm.html").Funcs(funcMap).
		ParseFS(templatesFS,
			"templates/_confirm.html",
			"templates/_torrent_meta.html",
			"templates/_history.html",
			"templates/_enqueue_progress.html")
	if err != nil {
		return nil, fmt.Errorf("parse confirm: %w", err)
	}
	confirmNoRule, err := template.New("_confirm_norule.html").Funcs(funcMap).
		ParseFS(templatesFS,
			"templates/_confirm_norule.html",
			"templates/_torrent_meta.html",
			"templates/_history.html",
			"templates/_enqueue_form.html",
			"templates/_enqueue_form_row.html",
			"templates/_enqueue_progress.html")
	if err != nil {
		return nil, fmt.Errorf("parse confirm_norule: %w", err)
	}
	enqueueFormRow, err := template.New("_enqueue_form_row.html").Funcs(funcMap).
		ParseFS(templatesFS, "templates/_enqueue_form_row.html")
	if err != nil {
		return nil, fmt.Errorf("parse enqueue_form_row: %w", err)
	}
	// importModal renders the "import torrent" modal triggered by the
	// header link. Shares the .enqueue-progress shimmer + step list with
	// the regular enqueue flow via _import_progress.html.
	importModal, err := template.New("_import.html").Funcs(funcMap).
		ParseFS(templatesFS,
			"templates/_import.html",
			"templates/_import_progress.html")
	if err != nil {
		return nil, fmt.Errorf("parse import: %w", err)
	}
	torrentMeta, err := template.New("_torrent_meta.html").Funcs(funcMap).
		ParseFS(templatesFS, "templates/_torrent_meta.html")
	if err != nil {
		return nil, fmt.Errorf("parse torrent_meta: %w", err)
	}
	disk, err := template.New("_disk.html").Funcs(funcMap).ParseFS(templatesFS, "templates/_disk.html")
	if err != nil {
		return nil, fmt.Errorf("parse disk: %w", err)
	}
	return &renderer{
		disk:           disk,
		layout:         layout,
		rows:           rows,
		pagination:     pagination,
		confirm:        confirm,
		confirmNoRule:  confirmNoRule,
		enqueueFormRow: enqueueFormRow,
		torrentMeta:    torrentMeta,
		importModal:    importModal,
	}, nil
}

// humanAgo returns a coarse human-readable relative time given a unix-seconds
// timestamp. Returns "just now" for deltas < 60s, "?" for zero or future
// timestamps. Buckets: minutes, hours, days, then years past 365d (with
// one decimal place; integer-valued years drop the decimal and switch
// to the singular "year" when the value is exactly 1).
func humanAgo(ts int64) string {
	if ts == 0 {
		return "?"
	}
	d := time.Since(time.Unix(ts, 0))
	if d < 0 {
		return "?"
	}
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 365*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	default:
		// round to one decimal place. integer-valued years (1.0, 2.0, …)
		// render without the trailing ".0" — "1 year ago" / "2 years ago"
		// reads cleaner than "1.0 year ago".
		y := math.Round(float64(d)/float64(365*24*time.Hour)*10) / 10
		var num string
		if y == math.Trunc(y) {
			num = strconv.Itoa(int(y))
		} else {
			num = strconv.FormatFloat(y, 'f', 1, 64)
		}
		unit := "years"
		if y == 1 {
			unit = "year"
		}
		return num + " " + unit + " ago"
	}
}

// isoUTC formats a unix-seconds timestamp as RFC3339 in UTC. Used as the
// hover-tooltip text on the "first seen" cell so the user can see the exact
// moment without leaving the table. Returns "" for the zero timestamp so the
// title attribute disappears in that case rather than rendering "1970-01-01…".
func isoUTC(ts int64) string {
	if ts == 0 {
		return ""
	}
	return time.Unix(ts, 0).UTC().Format(time.RFC3339)
}

// staticHandler serves the embedded static/ subtree under /static/. The
// io/fs.Sub call strips the leading "static/" so /static/app.css resolves
// to static/app.css inside the embedded fs.
func staticHandler() http.Handler {
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		// embed guarantees this directory exists — panic would only fire if
		// someone removed the //go:embed directive without updating this.
		panic(fmt.Sprintf("static subtree missing: %v", err))
	}
	return http.StripPrefix("/static/", http.FileServer(http.FS(sub)))
}
