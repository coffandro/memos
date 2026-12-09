package profile

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/pkg/errors"
)

// Profile is the configuration to start main server.
type Profile struct {
	// Demo indicates if the server is in demo mode
	Demo bool
	// Addr is the binding address for server
	Addr string
	// Port is the binding port for server
	Port int
	// UNIXSock is the IPC binding path. Overrides Addr and Port
	UNIXSock string
	// Data is the data directory
	Data string
	// DSN points to where memos stores its own data. For the files driver it is
	// the directory that holds the Markdown notes.
	DSN string
	// Driver is the database driver: sqlite, mysql, postgres, or files.
	Driver string
	// FilesMetadata selects where the files driver keeps memo metadata:
	// frontmatter (default), json, or db.
	FilesMetadata string
	// Version is the current version of server
	Version string
	// Commit is the current build commit of server
	Commit string
	// InstanceURL is the canonical external URL of the Memos instance.
	InstanceURL string
	// RateLimit enables the request rate limiter. Off restores unbounded behavior.
	RateLimit bool
	// TrustedProxies lists the proxies whose forwarding headers identify the
	// client: CIDRs, addresses, or the keywords "private" and "none".
	TrustedProxies []string
}

func checkDataDir(dataDir string) (string, error) {
	// Convert to absolute path if relative path is supplied.
	if !filepath.IsAbs(dataDir) {
		// Use current working directory, not the binary's directory
		// This ensures we use the actual working directory where the process runs
		absDir, err := filepath.Abs(dataDir)
		if err != nil {
			return "", err
		}
		dataDir = absDir
	}

	// Trim trailing \ or / in case user supplies
	dataDir = strings.TrimRight(dataDir, "\\/")
	if _, err := os.Stat(dataDir); err != nil {
		return "", errors.Wrapf(err, "unable to access data folder %s", dataDir)
	}
	return dataDir, nil
}

func (p *Profile) Validate() error {
	if p.Demo && p.Driver != "sqlite" {
		return errors.Errorf("demo mode requires the sqlite database driver, got %q", p.Driver)
	}

	instanceURL, err := normalizeInstanceURL(p.InstanceURL)
	if err != nil {
		return err
	}
	p.InstanceURL = instanceURL

	// Set default data directory if not specified
	if p.Data == "" {
		if runtime.GOOS == "windows" {
			p.Data = filepath.Join(os.Getenv("ProgramData"), "memos")
		} else {
			// On Linux/macOS, check if /var/opt/memos exists and is writable (Docker scenario)
			if info, err := os.Stat("/var/opt/memos"); err == nil && info.IsDir() {
				// Check if we can write to this directory
				testFile := filepath.Join("/var/opt/memos", ".write-test")
				if err := os.WriteFile(testFile, []byte("test"), 0600); err == nil {
					os.Remove(testFile)
					p.Data = "/var/opt/memos"
				} else {
					// /var/opt/memos exists but is not writable, use current directory
					slog.Warn("/var/opt/memos is not writable, using current directory")
					p.Data = "."
				}
			} else {
				// /var/opt/memos doesn't exist, use current directory (local development)
				p.Data = "."
			}
		}
	}

	// Create data directory if it doesn't exist
	if _, err := os.Stat(p.Data); os.IsNotExist(err) {
		if err := os.MkdirAll(p.Data, 0770); err != nil {
			slog.Error("failed to create data directory", slog.String("data", p.Data), slog.String("error", err.Error()))
			return err
		}
	}

	dataDir, err := checkDataDir(p.Data)
	if err != nil {
		slog.Error("failed to check data directory", slog.String("data", p.Data), slog.String("error", err.Error()))
		return err
	}

	p.Data = dataDir
	if p.Driver == "files" {
		if err := p.validateFiles(); err != nil {
			return err
		}
	} else if p.FilesMetadata != "" && p.FilesMetadata != FilesMetadataFrontmatter {
		return errors.Errorf("files metadata %q requires the files database driver", p.FilesMetadata)
	}
	if p.Driver == "sqlite" && p.DSN == "" {
		mode := "prod"
		if p.Demo {
			mode = "demo"
		}
		dbFile := fmt.Sprintf("memos_%s.db", mode)
		p.DSN = filepath.Join(dataDir, dbFile)
	}

	return nil
}

// Files driver metadata modes.
const (
	// FilesMetadataFrontmatter keeps metadata in each note's YAML frontmatter.
	FilesMetadataFrontmatter = "frontmatter"
	// FilesMetadataJSON keeps metadata in one JSON file inside the notes directory.
	FilesMetadataJSON = "json"
	// FilesMetadataDB keeps metadata only in the index database.
	FilesMetadataDB = "db"
)

// SQLDriver returns the SQL database that holds the instance's tables. The
// files driver keeps everything but note files in SQLite, so it shares the
// SQLite migrations, seed, and filter dialect.
func (p *Profile) SQLDriver() string {
	if p.Driver == "files" {
		return "sqlite"
	}
	return p.Driver
}

// FilesIndexDSN returns the SQLite database the files driver keeps beside the
// notes: users, settings, and the memo index.
func (p *Profile) FilesIndexDSN() string {
	return filepath.Join(p.Data, "memos_files.db")
}

func (p *Profile) validateFiles() error {
	switch p.FilesMetadata {
	case "":
		p.FilesMetadata = FilesMetadataFrontmatter
	case FilesMetadataFrontmatter, FilesMetadataJSON, FilesMetadataDB:
	default:
		return errors.Errorf("unknown files metadata %q: use frontmatter, json, or db", p.FilesMetadata)
	}
	if p.DSN == "" {
		p.DSN = filepath.Join(p.Data, "notes")
	}
	notesDir, err := filepath.Abs(p.DSN)
	if err != nil {
		return errors.Wrap(err, "failed to resolve notes directory")
	}
	if err := os.MkdirAll(notesDir, 0770); err != nil {
		return errors.Wrapf(err, "failed to create notes directory %s", notesDir)
	}
	p.DSN = notesDir
	return nil
}

func normalizeInstanceURL(rawURL string) (string, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "", nil
	}

	instanceURL, err := url.Parse(rawURL)
	if err != nil {
		return "", errors.Wrap(err, "failed to parse instance URL")
	}
	if instanceURL.Scheme != "http" && instanceURL.Scheme != "https" {
		return "", errors.Errorf("instance URL must use http or https, got %q", instanceURL.Scheme)
	}
	if instanceURL.Host == "" {
		return "", errors.New("instance URL must include a host")
	}
	if instanceURL.User != nil {
		return "", errors.New("instance URL must not include user credentials")
	}
	if instanceURL.RawQuery != "" || instanceURL.Fragment != "" {
		return "", errors.New("instance URL must not include a query or fragment")
	}

	instanceURL.Path = strings.TrimRight(instanceURL.Path, "/")
	instanceURL.RawPath = strings.TrimRight(instanceURL.RawPath, "/")
	return instanceURL.String(), nil
}
