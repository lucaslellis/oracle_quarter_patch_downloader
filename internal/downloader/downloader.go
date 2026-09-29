package downloader

import "time"

// Downloader mirrors OraclePatchDownloader: credentials, wanted
// platforms, target dir, parallelism, and the authed HTTP client.
// Catalog state arrives via InitializeDownloader.
type Downloader struct {
	username        string
	password        string
	wantedPlatforms []string
	targetDir       string
	maxWorkers      int
	client          *Client
	loggedIn        bool
	catalog         *Catalog
	// idleTimeout bounds silence between received chunks (mirrors
	// requests' read timeout); never a total deadline. Tests shrink it.
	idleTimeout time.Duration
	// segmentedSem serializes multi-segment downloads: at most one
	// segmented file in flight, so large files get the full segment
	// fan-out instead of competing N-files x N-segments (the Python
	// side allows up to maxWorkers*4 concurrent streams). Small
	// single-stream files never take it and still fill all workers.
	// Capacity 1 + ctx-aware wait: queued files abort on user cancel,
	// and the holder never waits on waiters, so no deadlock.
	segmentedSem chan struct{}
}

// New builds a Downloader, mirroring __init__ (maxWorkers <= 0 falls
// back to sequential, like `max_workers if max_workers and
// max_workers > 0 else 1`).
func New(username, password string, wantedPlatforms []string, targetDir string, maxWorkers int) *Downloader {
	if maxWorkers <= 0 {
		maxWorkers = 1
	}
	// Size the idle pool for the worst case the engine can reach: every
	// worker slot filled plus the segment fan-out of the single
	// concurrent segmented file.
	pooled := maxWorkers + maxSegmentsPerFile
	return &Downloader{
		username:        username,
		password:        password,
		wantedPlatforms: wantedPlatforms,
		targetDir:       targetDir,
		maxWorkers:      maxWorkers,
		client:          newClient(pooled),
		idleTimeout:     requestTimeout,
		segmentedSem:    make(chan struct{}, 1),
	}
}

// segmentsPerFile mirrors __segments_per_file: the Range-segment fan-out
// for large files.
func (d *Downloader) segmentsPerFile() int {
	if d.maxWorkers <= 1 {
		return 1
	}
	return min(d.maxWorkers, maxSegmentsPerFile)
}
