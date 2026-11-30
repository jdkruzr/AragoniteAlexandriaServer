// Package library exposes a single-library runtime. It has no knowledge of
// customer directories, payment providers, or multi-tenant host routing.
package library

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/generation"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/host"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/identity"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/mcptools"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/minutes"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/noteactions"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/notes"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/oauth"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/pg"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/providers"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/reader"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/readersearch"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/recognition"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/settings"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/speech"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/taskdb"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/taskhost"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/tasksvc"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/web"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/api"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/auth"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/blob"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/boox"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/database"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/jobs"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/tasks"
	"github.com/jdkruzr/AragoniteAlexandriaServer/schema"
)

type BlobStore = blob.Store
type BlobInfo = blob.Info
type S3Config = blob.S3Config
type Job = jobs.Job
type Launcher = jobs.Launcher
type JobHandler func(context.Context, Job, BlobStore) error
type Action string

const (
	Read    Action = "read"
	Write   Action = "write"
	Process Action = "process"
	Export  Action = "export"
)

var ErrUnavailable = errors.New("library unavailable")
var ErrReadOnly = errors.New("library is read-only")

// Authenticator must validate the request and bind it to the supplied library.
// The standalone default uses credentials stored in that library's database.
type Authenticator func(context.Context, *http.Request, string) error
type Policy func(context.Context, string, Action) error
type NativeBOOXConfig = boox.Config

type ProviderSettings = providers.Bootstrap
type ProviderConfig = providers.Config
type OCRProviderConfig = providers.OCRConfig
type EmbeddingProviderConfig = providers.EmbedConfig

type Config struct {
	// Logger receives safe runtime diagnostics; nil uses slog.Default().
	Logger           *slog.Logger
	ProviderSettings *ProviderSettings
	NativeBOOX       *NativeBOOXConfig
	ID               string
	DatabaseURL      string
	Objects          BlobStore
	Authenticate     Authenticator
	// AuthenticateAccount approves device enrollment with the library owner's
	// account. Without it the local account (HTTP Basic) is used, unless a
	// custom Authenticate is set, in which case enrollment fails closed.
	AuthenticateAccount Authenticator
	// Pages configures the notebook page pipeline (recognition, embeddings).
	// The zero value indexes text boxes and device text only.
	Pages notes.Pipeline
	// PublicURL is the externally reachable base URL ("" = relative links).
	PublicURL      string
	Authorize      Policy
	Launcher       Launcher
	MaxConnections int
}

type Runtime struct {
	cfg     Config
	db      *sql.DB
	objects BlobStore
	sync    *host.Host
	// attachSecret signs public task-attachment URLs; stable across restarts.
	attachSecret string
	// uploadSecret signs one-time book upload addresses.
	uploadSecret  string
	mu            sync.Mutex
	closed        bool
	nativeContext context.Context
	nativeCancel  context.CancelFunc
	active        sync.WaitGroup
}

func NewS3(ctx context.Context, cfg S3Config) (BlobStore, error) { return blob.NewS3(ctx, cfg) }
func Migrations() schema.Runner                                  { return database.Migrator() }

// Initialize is a management operation, not a runtime startup side effect.
func Initialize(ctx context.Context, db *sql.DB, id string) error {
	parsed, err := uuid.Parse(id)
	if err != nil || parsed == uuid.Nil || parsed.String() != id {
		return errors.New("invalid library ID")
	}
	if err := database.Ready(ctx, db); err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO alexandria_library_runtime(singleton,library_id) VALUES(true,$1) ON CONFLICT(singleton) DO NOTHING`, id)
	if err != nil {
		return err
	}
	var actual string
	if err = db.QueryRowContext(ctx, `SELECT library_id::text FROM alexandria_library_runtime WHERE singleton`).Scan(&actual); err != nil {
		return err
	}
	if actual != id {
		return errors.New("database belongs to a different library")
	}
	return nil
}

func Open(ctx context.Context, cfg Config) (*Runtime, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.NativeBOOX != nil {
		if err := cfg.NativeBOOX.Validate(); err != nil {
			return nil, err
		}
	}
	objects, err := blob.ForLibrary(cfg.Objects, cfg.ID)
	if err != nil {
		return nil, err
	}
	db, err := database.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, err
	}
	failed := true
	defer func() {
		if failed {
			db.Close()
		}
	}()
	if cfg.MaxConnections == 0 {
		cfg.MaxConnections = 4
	}
	if cfg.MaxConnections < 1 || cfg.MaxConnections > 64 {
		return nil, errors.New("invalid pool limit")
	}
	database.ConfigurePool(db, cfg.MaxConnections)
	if err := database.Ready(ctx, db); err != nil {
		return nil, err
	}
	var id string
	if err := db.QueryRowContext(ctx, `SELECT library_id::text FROM alexandria_library_runtime WHERE singleton`).Scan(&id); err != nil {
		return nil, err
	}
	if id != cfg.ID {
		return nil, errors.New("database belongs to a different library")
	}
	if cfg.Launcher == nil {
		cfg.Launcher = jobs.LocalLauncher{}
	}
	// The server's authoring site and first library generation are plain DML,
	// idempotent, and survive restarts.
	if err := identity.EnsureSite(ctx, db); err != nil {
		return nil, err
	}
	if err := generation.Ensure(ctx, db); err != nil {
		return nil, err
	}
	protocol, err := host.New()
	if err != nil {
		return nil, err
	}
	secret, err := settings.EnsureSecret(ctx, db, settings.TaskAttachSecret)
	if err != nil {
		return nil, err
	}
	uploadSecret, err := settings.EnsureSecret(ctx, db, settings.BookUploadSecret)
	if err != nil {
		return nil, err
	}
	if cfg.ProviderSettings != nil {
		if err := (providers.Store{DB: db, Bootstrap: *cfg.ProviderSettings, LibraryID: cfg.ID}).Ensure(ctx); err != nil {
			return nil, err
		}
	}
	nativeContext, nativeCancel := context.WithCancel(context.Background())
	failed = false
	return &Runtime{nativeContext: nativeContext, nativeCancel: nativeCancel, cfg: cfg, db: db, objects: objects, sync: protocol, attachSecret: secret, uploadSecret: uploadSecret}, nil
}

func (r *Runtime) Close() error {
	r.mu.Lock()
	r.closed = true
	if r.nativeCancel != nil {
		r.nativeCancel()
	}
	r.mu.Unlock()
	r.active.Wait()
	return r.db.Close()
}

func (r *Runtime) admit(ctx context.Context, action Action) (*sql.Conn, func(), error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, nil, ErrUnavailable
	}
	r.active.Add(1)
	r.mu.Unlock()
	conn, err := r.db.Conn(ctx)
	if err != nil {
		r.active.Done()
		return nil, nil, err
	}
	var acquired bool
	if err = conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock_shared($1)`, schema.LockID).Scan(&acquired); err != nil || !acquired {
		if err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		conn.Close()
		r.active.Done()
		return nil, nil, ErrUnavailable
	}
	done := func() { schema.ReleaseLock(conn, true); r.active.Done() }
	var mode string
	if err = conn.QueryRowContext(ctx, `SELECT mode FROM alexandria_library_runtime WHERE singleton AND library_id=$1`, r.cfg.ID).Scan(&mode); err != nil {
		done()
		return nil, nil, err
	}
	if mode == "maintenance" || mode == "suspended" {
		done()
		return nil, nil, ErrUnavailable
	}
	if mode == "read_only" && (action == Write || action == Process) {
		done()
		return nil, nil, ErrReadOnly
	}
	// Recheck schema AFTER admission, including a migration by another process.
	if err = Migrations().CheckConnection(ctx, conn); err != nil {
		done()
		return nil, nil, err
	}
	if r.cfg.Authorize != nil {
		if err = r.cfg.Authorize(ctx, r.cfg.ID, action); err != nil {
			done()
			return nil, nil, err
		}
	}
	return conn, done, nil
}

func (r *Runtime) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	action := Write
	switch req.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, "PROPFIND", "REPORT":
		action = Read
	}
	if r.cfg.NativeBOOX != nil && boox.RequiresWrite(req) {
		action = Write
	}
	conn, done, err := r.admit(req.Context(), action)
	if err != nil {
		code := http.StatusServiceUnavailable
		if errors.Is(err, ErrReadOnly) {
			code = http.StatusForbidden
		} else {
			w.Header().Set("Retry-After", "30")
		}
		http.Error(w, http.StatusText(code), code)
		return
	}
	defer done()
	pages := r.cfg.Pages
	var providerStore *providers.Store
	var providerSnapshot providers.Snapshot
	loadPages := func() bool {
		var e error
		pages, providerStore, providerSnapshot, e = r.pageConfiguration(req.Context(), conn)
		if e != nil {
			http.Error(w, "Provider configuration unavailable", 503)
			return false
		}
		return true
	}
	ownerAuthenticated := false
	if strings.HasPrefix(req.URL.Path, "/jobs") || r.cfg.ProviderSettings != nil && (accountSettingsPage(req.URL.Path) || strings.HasPrefix(req.URL.Path, "/settings/providers") || strings.HasPrefix(req.URL.Path, "/settings/semantic") || strings.HasPrefix(req.URL.Path, "/settings/minutes")) {
		if e := r.account(conn)(req); e != nil {
			w.Header().Set("WWW-Authenticate", `Basic realm="Aragonite Alexandria Server"`)
			http.Error(w, "unauthorized", 401)
			return
		}
		if r.cfg.Authenticate == nil && r.cfg.AuthenticateAccount == nil {
			ownerAuthenticated = true
			username, _, _ := req.BasicAuth()
			req = req.WithContext(auth.WithIdentity(req.Context(), username))
		}
	}
	var booxSummary func(context.Context) (web.SourceSummary, error)
	var booxWork web.BOOXWorkFunc
	var booxDevices func(context.Context) (web.BOOXDevices, error)
	var booxOperator func(context.Context) (web.BOOXOperator, error)
	var native *boox.Service
	if r.cfg.NativeBOOX != nil {
		native = &boox.Service{Logger: r.cfg.Logger, Config: *r.cfg.NativeBOOX, DB: conn, Objects: r.objects, LibraryID: r.cfg.ID, RecognitionEnabled: pages.OCR != nil}
		if err := native.ResolveIdentity(req.Context()); err != nil {
			http.Error(w, "native identity unavailable", http.StatusServiceUnavailable)
			return
		}
		booxSummary = native.Summary
		booxWork = native.Work
		booxDevices = native.Devices
		booxOperator = native.OperatorFacts
		if native.Owns(req) {
			ctx, cancel := context.WithCancel(req.Context())
			stop := context.AfterFunc(r.nativeContext, cancel)
			defer func() { stop(); cancel() }()
			native.ServeHTTP(w, req.WithContext(ctx))
			return
		}
		if boox.OwnsDAV(req.URL.Path) {
			if err := r.account(conn)(req); err != nil {
				w.Header().Set("WWW-Authenticate", `Basic realm="Aragonite Alexandria Server"`)
				http.Error(w, "unauthorized", 401)
				return
			}
			native.DAV(w, req)
			return
		}
		if req.URL.Path == "/boox" || strings.HasPrefix(req.URL.Path, "/boox/") || strings.HasPrefix(req.URL.Path, "/api/v1/boox/admin/") {
			if err := r.account(conn)(req); err != nil {
				if req.URL.Path == "/boox" || strings.HasPrefix(req.URL.Path, "/boox/") {
					w.Header().Set("WWW-Authenticate", `Basic realm="Aragonite Alexandria Server"`)
				}
				http.Error(w, "unauthorized", 401)
				return
			}
			if !loadPages() {
				return
			}
			native.RecognitionEnabled = pages.OCR != nil
			native.Minutes = minutesConfig(providerSnapshot)
			native.Actions = r.actionsConfig(providerSnapshot)
			native.Admin(w, req)
			return
		}
	}
	if host.Owns(req.URL.Path) {
		r.sync.Serve(host.Library{DB: conn, Objects: r.objects, Account: r.account(conn)}, w, req)
		return
	}
	taskDeps := taskhost.Deps{DB: conn, Objects: r.objects, Secret: r.attachSecret, PublicURL: r.cfg.PublicURL, Logger: r.cfg.Logger}
	if oauth.Public(req.URL.Path) {
		oauth.PublicHandler(conn, r.cfg.PublicURL).ServeHTTP(w, req)
		return
	}
	if mcpPath(req.URL.Path) && (req.Header.Get("Authorization") == "" || r.cfg.Authenticate == nil && auth.Bearer(req) == "") {
		// Lets an MCP client discover how to obtain a token (OAuth). MCP
		// takes tokens only: the account password never sits in an
		// assistant's configuration.
		oauth.Challenge(r.cfg.PublicURL, w, req)
		return
	}
	if taskhost.Owns(req.URL.Path) {
		// Public by design: CalDAV clients fetch ATTACH URLs without
		// credentials; each URL carries its own signature.
		taskhost.Attachments(taskDeps).ServeHTTP(w, req)
		return
	}
	if mcptools.OwnsUpload(req.URL.Path) {
		// Public by design: an assistant with a full token asked for this
		// address, and the address carries its own signature.
		d := mcptools.Deps{DB: conn, PublicURL: r.cfg.PublicURL, UploadSecret: r.uploadSecret}
		if native != nil {
			d.BOOX = *native
		}
		mcptools.UploadHandler(d).ServeHTTP(w, req)
		return
	}
	if !loadPages() {
		return
	}
	mux := http.NewServeMux()
	searcher := notes.Searcher{DB: conn, Embedder: pages.Embedder}
	if providerStore != nil && providerSnapshot.Config.Embedding.Enabled {
		searcher.Embedder, searcher.Generation, err = providerStore.ActiveEmbedder(req.Context())
		if err != nil {
			http.Error(w, "Search configuration unavailable", 503)
			return
		}
	}
	mux.Handle("GET /api/v1/search", searcher.Handler())
	mcp := admittedHandler(func() http.Handler {
		d := mcptools.Deps{DB: conn, Objects: r.objects, Search: searcher, PublicURL: r.cfg.PublicURL, Version: web.Version, UploadSecret: r.uploadSecret,
			Tasks: tasksvc.NewTaskService(taskdb.NewStore(conn), nil)}
		if native != nil {
			library := *native
			library.Minutes, library.Actions = minutesConfig(providerSnapshot), r.actionsConfig(providerSnapshot)
			library.RecognitionEnabled = pages.OCR != nil
			d.BOOX = library
		}
		d.Catalog = r.recognitionCatalog(conn)
		if pages.OCR != nil {
			d.Recognizer = pages.OCR.Model()
		}
		return mcptools.Handler(d)
	})
	mux.Handle("/mcp", mcp)
	mux.Handle("/mcp/", mcp)
	mux.Handle(taskhost.Prefix+"/", admittedHandler(func() http.Handler { return taskhost.CalDAV(taskDeps) }))
	mux.Handle("/.well-known/caldav", taskhost.WellKnown())
	mux.Handle("/.well-known/caldav/", taskhost.WellKnown())
	status := web.Status{NativeBOOX: r.cfg.NativeBOOX != nil}
	if pages.OCR != nil {
		status.OCR = pages.OCR.Model()
	}
	if searcher.Embedder != nil {
		status.Embedding = searcher.Embedder.Model()
	}
	mux.Handle("/", admittedHandler(func() http.Handler {
		return web.Handler(web.Deps{Logger: r.cfg.Logger, LocalPasswords: r.cfg.Authenticate == nil, RecognitionCatalog: r.recognitionCatalog(conn), Providers: providerStore, DB: conn, Objects: r.objects, Search: searcher, PublicURL: r.cfg.PublicURL, Status: status, BOOXSummary: booxSummary, BOOXWork: booxWork, BOOXDevices: booxDevices, BOOXOperator: booxOperator})
	}))
	api.Tasks{Store: tasks.NewStore(conn)}.Register(mux)
	api.Jobs{Service: jobs.Service{Store: jobs.NewStore(conn), Launcher: r.cfg.Launcher}}.Register(mux)
	if r.cfg.Authenticate != nil {
		if err := r.cfg.Authenticate(req.Context(), req, r.cfg.ID); err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, req)
		return
	}
	if ownerAuthenticated {
		mux.ServeHTTP(w, req)
		return
	}
	guarded := auth.ReadOnlyGuard(mux, mcpPath)
	if mcpPath(req.URL.Path) {
		// A revoked or mistyped token gets the OAuth challenge, so the
		// client knows to sign in again.
		session, err := auth.NewStore(conn).AuthenticateScoped(req.Context(), "", "", auth.Bearer(req))
		if errors.Is(err, auth.ErrInvalidToken) {
			oauth.Challenge(r.cfg.PublicURL, w, req)
			return
		} else if err != nil {
			http.Error(w, "Sign-in is unavailable", http.StatusServiceUnavailable)
			return
		}
		guarded.ServeHTTP(w, req.WithContext(session.With(req.Context())))
		return
	}
	auth.NewStore(conn).Middleware(guarded).ServeHTTP(w, req)
}

// mcpPath reports the MCP endpoint, which enforces token scopes by offering
// read-scoped clients only the tools that read.
func mcpPath(path string) bool { return path == "/mcp" || strings.HasPrefix(path, "/mcp/") }

// account approves enrollment only. Bearer tokens (operator API or device
// keys) are never enrollment authority.
func (r *Runtime) account(conn *sql.Conn) identity.AccountCheck {
	return func(req *http.Request) error {
		if r.cfg.AuthenticateAccount != nil {
			return r.cfg.AuthenticateAccount(req.Context(), req, r.cfg.ID)
		}
		if r.cfg.Authenticate != nil {
			return identity.ErrAccount
		}
		username, password, ok := req.BasicAuth()
		if !ok || username == "" {
			return identity.ErrAccount
		}
		if _, err := auth.NewStore(conn).Authenticate(req.Context(), username, password, ""); err != nil {
			return identity.ErrAccount
		}
		return nil
	}
}

func (r *Runtime) RunJob(ctx context.Context, id uuid.UUID, owner string) error {
	conn, done, err := r.admit(ctx, Process)
	if err != nil {
		return err
	}
	defer done()
	runner := jobs.Runner{Store: jobs.NewStore(conn), Owner: owner, Lease: 15 * time.Minute, Handlers: map[string]jobs.Handler{
		"blob.verify": func(ctx context.Context, job jobs.Job) error {
			var p struct {
				Key  string `json:"key"`
				Size int64  `json:"size"`
			}
			if err := json.Unmarshal(job.Payload, &p); err != nil {
				return errors.New("invalid verification payload")
			}
			info, err := r.objects.Stat(ctx, p.Key)
			if err != nil {
				return errors.New("object verification failed")
			}
			if info.Size != p.Size {
				return errors.New("object length mismatch")
			}
			return nil
		},
	}}
	return runner.RunOne(ctx, id)
}

// ReadObject is admitted for the full stream lifetime, so replacement/upgrade
// cannot race a download. Its caller authenticates the owner before calling it.
func (r *Runtime) ReadObject(ctx context.Context, key string) (io.ReadCloser, BlobInfo, error) {
	_, done, err := r.admit(ctx, Export)
	if err != nil {
		return nil, BlobInfo{}, err
	}
	reader, info, err := r.objects.Get(ctx, key)
	if err != nil {
		done()
		return nil, BlobInfo{}, err
	}
	return &admittedReader{ReadCloser: reader, done: done}, info, nil
}

type admittedReader struct {
	io.ReadCloser
	done func()
	once sync.Once
	err  error
}

// WorkOnce is bounded: shared hosting schedulers can rotate libraries after each
// call, while the standalone process can simply poll its one library.
func (r *Runtime) WorkOnce(ctx context.Context, owner string) (bool, error) {
	conn, done, err := r.admit(ctx, Process)
	if err != nil {
		return false, err
	}
	var id uuid.UUID
	err = conn.QueryRowContext(ctx, `SELECT id FROM alexandria_jobs WHERE status='pending' AND available_at<=now() AND attempts<max_attempts ORDER BY available_at,created_at LIMIT 1`).Scan(&id)
	done()
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, r.RunJob(ctx, id, owner)
}

func (r *Runtime) Reconcile(ctx context.Context) (int64, error) {
	conn, done, err := r.admit(ctx, Process)
	if err != nil {
		return 0, err
	}
	defer done()
	return jobs.NewStore(conn).RequeueExpired(ctx)
}

// MaterializeReader drains pending reader rows into the reader mirrors: one
// bounded sweep (it repeats only while rows keep resolving dependencies).
func (r *Runtime) MaterializeReader(ctx context.Context) (int, error) {
	conn, done, err := r.admit(ctx, Process)
	if err != nil {
		return 0, err
	}
	defer done()
	store := reader.Store{DB: conn}
	if pending, err := store.HasPending(ctx); err != nil || !pending {
		return 0, err
	}
	return store.Sweep(ctx, 32, 64)
}

// IndexReader hands reader journal changes to annotation search and indexes
// up to max jobs (each bounded to a page of annotations).
func (r *Runtime) IndexReader(ctx context.Context, max int) (int, error) {
	conn, done, err := r.admit(ctx, Process)
	if err != nil {
		return 0, err
	}
	defer done()
	search := readersearch.New(conn)
	if _, err := search.Pump(ctx); err != nil {
		return 0, err
	}
	n := 0
	for n < max && ctx.Err() == nil {
		more, err := search.Step(ctx, 32)
		if err != nil {
			// A failed job is durable and retried later; keep the step bounded.
			return n, err
		}
		if !more {
			break
		}
		n++
	}
	return n, nil
}

// ProcessPages runs the page pipeline for up to max due pages.
func (r *Runtime) ProcessPages(ctx context.Context, max int) (int, error) {
	conn, done, err := r.admit(ctx, Process)
	if err != nil {
		return 0, err
	}
	defer done()

	n, idle := 0, 0
	for turn := 0; n < max && idle < 5 && ctx.Err() == nil; turn++ {
		pages, _, snapshot, err := r.pageConfiguration(ctx, conn)
		if err != nil {
			return n, err
		}
		found := false
		// Embedding has its own loop (ProcessIndex): a slow embedder must not
		// hold up recognition or library-run preparation.
		switch turn % 5 {
		case 0:
			found, err = pages.Step(ctx, conn)
		case 1:
			if r.cfg.NativeBOOX != nil {
				native := boox.Service{Logger: r.cfg.Logger, Config: *r.cfg.NativeBOOX, DB: conn, Objects: r.objects, LibraryID: r.cfg.ID, RecognitionEnabled: pages.OCR != nil, RecognitionIdentity: pages.OCRIdentity, RecognitionRevision: pages.SettingsRevision, Actions: r.actionsConfig(snapshot)}
				if err = native.ResolveIdentity(ctx); err == nil {
					found, err = native.ProcessPageIndex(ctx, pages.OCR, pages.Prompt)
				}
			}
		case 4:
			// Note actions queued by recognition. They still run if their
			// settings changed meanwhile, failing with guidance when a model is off.
			if r.cfg.NativeBOOX != nil {
				native := boox.Service{Logger: r.cfg.Logger, Config: *r.cfg.NativeBOOX, DB: conn, Objects: r.objects, LibraryID: r.cfg.ID, Actions: r.actionsConfig(snapshot)}
				if err = native.ResolveIdentity(ctx); err == nil {
					var summary noteactions.Completer
					if snapshot.Config.Summary.Enabled {
						summary = snapshot.SummaryClient()
					}
					found, err = native.ProcessNoteActions(ctx, pages.OCR, summary)
				}
			}
		case 2:
			found, err = (recognition.Store{DB: conn}).StepRun(ctx, r.recognitionCatalog(conn), pages.OCR != nil)
		case 3:
			if r.cfg.NativeBOOX != nil {
				native := boox.Service{Logger: r.cfg.Logger, Config: *r.cfg.NativeBOOX, DB: conn, Objects: r.objects, LibraryID: r.cfg.ID, Minutes: minutesConfig(snapshot), RecognitionEnabled: pages.OCR != nil}
				if err = native.ResolveIdentity(ctx); err == nil {
					// Queued work fails with guidance when its provider is off.
					var stt *speech.Client
					var summary minutes.Completer
					if snapshot.Config.Transcription.Enabled {
						stt = snapshot.SpeechClient()
					}
					if snapshot.Config.Summary.Enabled {
						summary = snapshot.SummaryClient()
					}
					found, err = native.ProcessMinutes(ctx, stt, summary, snapshot.Config.Summary.Model, snapshot.TranscriptionIdentity())
					if !found && err == nil {
						c := snapshot.Config
						found, err = native.AutoProcess(ctx, boox.AutoConfig{Recognize: c.AutoRecognize(), Summarize: c.AutoSummarize(), Seed: c.Automatic.Since, SummarizeQuiet: time.Duration(c.Automatic.SummarizeWaitMinutes()) * time.Minute}, minutesConfig(snapshot))
					}
				}
			}
		}
		if err != nil {
			return n, err
		}
		if found {
			n++
			idle = 0
		} else {
			idle++
		}
	}

	return n, nil
}

// ProcessIndex embeds up to max records for search by meaning. It runs in its
// own loop beside ProcessPages, so a slow embedder doesn't hold up recognition.
func (r *Runtime) ProcessIndex(ctx context.Context, max int) (int, error) {
	conn, done, err := r.admit(ctx, Process)
	if err != nil {
		return 0, err
	}
	defer done()
	n := 0
	for n < max && ctx.Err() == nil {
		_, store, snapshot, err := r.pageConfiguration(ctx, conn)
		if err != nil {
			return n, err
		}
		if store == nil || !snapshot.Config.Embedding.Enabled {
			return n, nil
		}
		found, err := store.ProcessIndex(ctx)
		if err != nil || !found {
			return n, err
		}
		n++
	}
	return n, nil
}

// AssetGrace is how long an unreferenced chunk object survives. It must
// exceed any plausible gap between a chunk PUT and its row commit.
const AssetGrace = 7 * 24 * time.Hour

// CollectAssets removes up to limit orphaned asset chunk objects, and
// Library thumbnails unused for 60 days.
func (r *Runtime) CollectAssets(ctx context.Context, limit int) (int, error) {
	conn, done, err := r.admit(ctx, Process)
	if err != nil {
		return 0, err
	}
	defer done()
	// Library page thumbnails nobody has looked at for a while are drawn
	// again if they're ever wanted.
	if _, err := conn.ExecContext(ctx, `DELETE FROM alexandria_page_thumb WHERE accessed_at < now()-interval '60 days'`); err != nil {
		return 0, err
	}
	return host.Assets(host.Library{DB: conn, Objects: r.objects}).CollectGarbage(ctx, AssetGrace, limit)
}

func (r *admittedReader) Close() error {
	r.once.Do(func() { r.err = r.ReadCloser.Close(); r.done() })
	return r.err
}

// ProcessNativeBOOX runs bounded journal ingestion and a bounded publication batch.
func (r *Runtime) ProcessNativeBOOX(ctx context.Context) (int, error) {
	if r.cfg.NativeBOOX == nil {
		return 0, nil
	}
	conn, done, err := r.admit(ctx, Process)
	if err != nil {
		return 0, err
	}
	defer done()
	native := boox.Service{Logger: r.cfg.Logger, Config: *r.cfg.NativeBOOX, DB: conn, Objects: r.objects, LibraryID: r.cfg.ID, RecognitionEnabled: r.cfg.Pages.OCR != nil}
	n, err := native.Observe(ctx)
	// A folder copy queues hundreds of changes; drain a bounded batch per pass
	// so publication is not paced by indexing and jobs later in the loop.
	for i, start := 0, time.Now(); err == nil && i < 32 && time.Since(start) < 5*time.Second; i++ {
		var more bool
		if more, err = native.PublishOne(ctx); !more {
			break
		}
	}
	if err == nil {
		_, err = native.ProcessBookImport(ctx)
	}
	return n, err
}

// Each request/job gets an immutable database snapshot; there is no stale local cache.
func (r *Runtime) pageConfiguration(ctx context.Context, db pg.DB) (notes.Pipeline, *providers.Store, providers.Snapshot, error) {
	p := r.cfg.Pages
	if r.cfg.ProviderSettings == nil {
		return p, nil, providers.Snapshot{}, nil
	}
	s := &providers.Store{DB: db, Bootstrap: *r.cfg.ProviderSettings, LibraryID: r.cfg.ID}
	v, e := s.Load(ctx)
	if e != nil {
		return p, s, v, e
	}
	p.OCR = nil
	p.Embedder = nil
	p.Prompt = v.Config.OCR.Prompt
	p.OCRIdentity = v.OCRIdentity()
	p.SettingsRevision = v.Revision
	if v.Config.OCR.Enabled {
		p.OCR = v.OCRClient()
	}
	return p, s, v, nil
}

func (r *Runtime) actionsConfig(v providers.Snapshot) boox.ActionsConfig {
	a := v.Config.Actions
	ready, _ := v.Config.ActionsReady()
	return boox.ActionsConfig{Enabled: ready, Red: a.For("red"), Blue: a.For("blue"), TaskInstructions: a.TaskInstructions,
		EventInstructions: a.EventInstructions, PublicURL: r.cfg.PublicURL}
}

func minutesConfig(v providers.Snapshot) boox.MinutesConfig {
	t, m := v.Config.Transcription, v.Config.Summary
	return boox.MinutesConfig{Enabled: t.Enabled && m.Enabled, Transcriber: t.Model, Summarizer: m.Model, Identity: v.TranscriptionIdentity(), AutoSend: m.SendToBOOX, Instructions: m.Instructions, NoteLanguage: m.NoteLanguage}
}

func (r *Runtime) recognitionCatalog(db pg.DB) recognition.Catalog {
	return func(ctx context.Context, source, id string) (recognition.Notebook, error) {
		if source == "client" {
			return recognition.ClientNotebook(ctx, db, id)
		}
		if source == "boox" && r.cfg.NativeBOOX != nil {
			native := boox.Service{Logger: r.cfg.Logger, Config: *r.cfg.NativeBOOX, DB: db, Objects: r.objects, LibraryID: r.cfg.ID}
			if e := native.ResolveIdentity(ctx); e != nil {
				return recognition.Notebook{}, e
			}
			return native.RecognitionNotebook(ctx, id)
		}
		return recognition.Notebook{}, errors.New("Unknown source")
	}
}

// admittedHandler delays constructing a surface until the request is routed
// to it. The factory belongs to one admission; it is never cached or shared.
func admittedHandler(factory func() http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { factory().ServeHTTP(w, r) })
}

// accountSettingsPage reports a Settings page that shows provider settings,
// which needs the account itself rather than an API token when providers are
// configured by the deployment. The old addresses only redirect now.
func accountSettingsPage(path string) bool {
	switch path {
	case "/settings", "/settings/search", "/settings/models", "/settings/automatic", "/settings/actions", "/settings/operator",
		"/settings/devices", "/settings/calendar", "/settings/api", "/settings/recognition", "/settings/integrations":
		return true
	}
	return false
}
