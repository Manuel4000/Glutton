package engine

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Manuel4000/Glutton/internal/disk"
)

// Zip X-ray: a ZIP's table of contents sits at its end, so a couple of small
// range requests list everything inside, and any single entry can be fetched
// without downloading the rest of the archive.

const zipBlock = 256 << 10

type httpReaderAt struct {
	ctx      context.Context
	hc       *http.Client
	url      string
	headers  map[string]string
	size     int64
	mu       sync.Mutex
	blocks   map[int64][]byte
	requests atomic.Int64
	fetched  atomic.Int64
	onBytes  func(int64)
	spill    *os.File // a large entry's bytes, fetched in parallel to a temp file
	spillOff int64
	spillN   int64
}

func newHTTPReaderAt(ctx context.Context, hc *http.Client, rawURL string, headers map[string]string) (*httpReaderAt, string, error) {
	r := &httpReaderAt{ctx: ctx, hc: hc, url: rawURL, headers: headers, blocks: map[int64][]byte{}}
	// One request learns the size and checks range support.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	r.apply(req)
	req.Header.Set("Range", "bytes=0-0")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, "", err
	}
	resp.Body.Close()
	r.requests.Add(1)
	if resp.StatusCode != http.StatusPartialContent {
		if resp.StatusCode == 200 {
			return nil, "", errors.New("this server can't send parts of a file, so Glutton can't look inside without downloading it all")
		}
		return nil, "", errors.New(friendlyStatus(resp.StatusCode))
	}
	_, _, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
	if !ok || total <= 0 {
		return nil, "", errors.New("server didn't report the archive size")
	}
	r.size = total
	r.url = resp.Request.URL.String()
	return r, filenameFrom(resp, r.url, rawURL), nil
}

func (r *httpReaderAt) apply(req *http.Request) {
	for k, v := range r.headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Accept-Encoding", "identity")
}

func (r *httpReaderAt) fetch(off, n int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(r.ctx, http.MethodGet, r.url, nil)
	if err != nil {
		return nil, err
	}
	r.apply(req)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+n-1))
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		resp, err := r.hc.Do(req)
		if err != nil {
			lastErr = err
			time.Sleep(time.Duration(attempt+1) * 300 * time.Millisecond)
			continue
		}
		r.requests.Add(1)
		if resp.StatusCode != http.StatusPartialContent {
			resp.Body.Close()
			return nil, errors.New(friendlyStatus(resp.StatusCode))
		}
		buf := make([]byte, n)
		got, err := io.ReadFull(resp.Body, buf)
		resp.Body.Close()
		r.fetched.Add(int64(got))
		if r.onBytes != nil {
			r.onBytes(int64(got))
		}
		if err == nil {
			return buf, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func (r *httpReaderAt) block(i int64) ([]byte, error) {
	r.mu.Lock()
	b, ok := r.blocks[i]
	r.mu.Unlock()
	if ok {
		return b, nil
	}
	off := i * zipBlock
	b, err := r.fetch(off, min(zipBlock, r.size-off))
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	if len(r.blocks) > 64 {
		for k := range r.blocks {
			delete(r.blocks, k)
			if len(r.blocks) <= 48 {
				break
			}
		}
	}
	r.blocks[i] = b
	r.mu.Unlock()
	return b, nil
}

// ReadAt serves small reads (the directory) with exact ranges and larger ones from cached blocks.
func (r *httpReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off >= r.size {
		return 0, io.EOF
	}
	r.mu.Lock()
	sp, so, sn := r.spill, r.spillOff, r.spillN
	r.mu.Unlock()
	if sp != nil && off >= so && off+int64(len(p)) <= so+sn {
		return sp.ReadAt(p, off-so)
	}
	n := 0
	for n < len(p) && off+int64(n) < r.size {
		cur := off + int64(n)
		b, err := r.block(cur / zipBlock)
		if err != nil {
			return n, err
		}
		c := copy(p[n:], b[cur%zipBlock:])
		n += c
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// prefetch pulls [off, off+n) into the cache with parallel connections.
func (r *httpReaderAt) prefetch(off, n int64, conns int) error {
	first, last := off/zipBlock, (off+n-1)/zipBlock
	jobs := make(chan int64)
	errs := make(chan error, conns)
	var wg sync.WaitGroup
	for i := 0; i < conns; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for b := range jobs {
				if _, err := r.block(b); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	for b := first; b <= last; b++ {
		select {
		case jobs <- b:
		case err := <-errs:
			close(jobs)
			wg.Wait()
			return err
		}
	}
	close(jobs)
	wg.Wait()
	select {
	case err := <-errs:
		return err
	default:
	}
	return nil
}

// spillRange downloads [off, off+n) with parallel ranged requests into a temp file.
func (r *httpReaderAt) spillRange(off, n int64, conns int) error {
	f, err := os.CreateTemp("", "glutton-zip-*")
	if err != nil {
		return err
	}
	disk.Sparse(f) // chunks land slightly out of order
	const chunk = 4 << 20
	jobs := make(chan int64)
	errs := make(chan error, conns)
	var wg sync.WaitGroup
	for i := 0; i < conns; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for c := range jobs {
				b, err := r.fetch(off+c, min(chunk, n-c))
				if err == nil {
					_, err = f.WriteAt(b, c)
				}
				if err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	var ferr error
loop:
	for c := int64(0); c < n; c += chunk {
		select {
		case jobs <- c:
		case ferr = <-errs:
			break loop
		}
	}
	close(jobs)
	wg.Wait()
	if ferr == nil {
		select {
		case ferr = <-errs:
		default:
		}
	}
	if ferr != nil {
		f.Close()
		os.Remove(f.Name())
		return ferr
	}
	r.mu.Lock()
	r.spill, r.spillOff, r.spillN = f, off, n
	r.mu.Unlock()
	return nil
}

func (r *httpReaderAt) dropSpill() {
	r.mu.Lock()
	if r.spill != nil {
		r.spill.Close()
		os.Remove(r.spill.Name())
		r.spill = nil
	}
	r.mu.Unlock()
}

func (r *httpReaderAt) drop(off, n int64) {
	r.mu.Lock()
	for b := off / zipBlock; b <= (off+n-1)/zipBlock; b++ {
		delete(r.blocks, b)
	}
	r.mu.Unlock()
}

// ZipEntry is one item inside a remote archive.
type ZipEntry struct {
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	Packed   int64     `json:"packed"`
	Modified time.Time `json:"modified"`
	Dir      bool      `json:"dir"`
	OK       bool      `json:"ok"` // supported compression, not encrypted
}

type ZipListing struct {
	Name     string     `json:"name"`
	Size     int64      `json:"size"`
	Entries  []ZipEntry `json:"entries"`
	Requests int64      `json:"requests"`
	Fetched  int64      `json:"fetched"`
}

func zipSupported(f *zip.File) bool {
	return (f.Method == zip.Store || f.Method == zip.Deflate) && f.Flags&0x1 == 0
}

// ListZip reads a remote archive's table of contents.
func (m *Manager) ListZip(ctx context.Context, rawURL string, headers map[string]string) (*ZipListing, error) {
	if LooksLikeCurl(rawURL) {
		cr, err := ParseCurl(rawURL)
		if err != nil {
			return nil, err
		}
		rawURL, headers = cr.URL, cr.Headers
	}
	ra, name, err := newHTTPReaderAt(ctx, m.client, rawURL, headers)
	if err != nil {
		return nil, err
	}
	// The directory is at the end: warm the last block in one request.
	if ra.size > 0 {
		ra.block((ra.size - 1) / zipBlock)
	}
	zr, err := zip.NewReader(ra, ra.size)
	if err != nil {
		return nil, errors.New("couldn't read the archive's table of contents — it may not be a ZIP file")
	}
	l := &ZipListing{Name: name, Size: ra.size}
	for _, f := range zr.File {
		l.Entries = append(l.Entries, ZipEntry{Name: f.Name, Size: int64(f.UncompressedSize64), Packed: int64(f.CompressedSize64),
			Modified: f.Modified, Dir: strings.HasSuffix(f.Name, "/"), OK: zipSupported(f)})
	}
	sort.Slice(l.Entries, func(i, j int) bool { return l.Entries[i].Name < l.Entries[j].Name })
	l.Requests, l.Fetched = ra.requests.Load(), ra.fetched.Load()
	return l, nil
}

// safeJoin keeps archive paths inside dir (no "zip slip").
func safeJoin(dir, name string) string {
	parts := strings.Split(strings.ReplaceAll(name, "\\", "/"), "/")
	clean := []string{dir}
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			continue
		}
		clean = append(clean, sanitizeFilename(p))
	}
	return filepath.Join(clean...)
}

// runZip extracts selected entries of a remote archive.
func (d *Download) runZip() {
	d.mu.Lock()
	src, names, dir, headers := d.opts.URLs[0], d.opts.ZipEntries, d.dir, d.opts.Headers
	d.status = StatusProbing
	d.mu.Unlock()
	ra, zipName, err := newHTTPReaderAt(d.ctx, d.mgr.client, src, headers)
	if err != nil {
		if d.ctx.Err() == nil {
			d.setError(err.Error())
		}
		return
	}
	ra.block((ra.size - 1) / zipBlock)
	zr, err := zip.NewReader(ra, ra.size)
	if err != nil {
		d.setError("couldn't read the archive's table of contents")
		return
	}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	var files []*zip.File
	var total int64
	for _, f := range zr.File {
		if want[f.Name] || (len(names) == 1 && names[0] == "*") {
			if strings.HasSuffix(f.Name, "/") {
				continue
			}
			files = append(files, f)
			total += int64(f.CompressedSize64)
		}
	}
	stem := strings.TrimSuffix(zipName, path.Ext(zipName))
	outDir := filepath.Join(dir, sanitizeFilename(stem))
	d.mu.Lock()
	d.filename = sanitizeFilename(stem)
	d.size = total
	d.status = StatusRunning
	d.startedAt = time.Now()
	d.secAt = time.Now()
	d.eventLocked("zip", "Read the table of contents of %s (%s) with %d small requests (%s) — fetching %d of %d entries (%s compressed)",
		zipName, HumanBytes(float64(ra.size)), ra.requests.Load(), HumanBytes(float64(ra.fetched.Load())), len(files), len(zr.File), HumanBytes(float64(total)))
	d.mu.Unlock()
	var got atomic.Int64
	ra.onBytes = func(n int64) {
		got.Add(n)
		d.recv.Add(n)
	}
	stop := make(chan struct{})
	go func() { // progress
		t := time.NewTicker(250 * time.Millisecond)
		defer t.Stop()
		last := time.Now()
		for {
			select {
			case <-stop:
				return
			case now := <-t.C:
				d.mu.Lock()
				dt := now.Sub(last).Seconds()
				last = now
				d.done.Store(min(got.Load(), total))
				recv := d.recv.Load()
				d.speed = ewma(d.speed, float64(recv-d.lastRecv)/dt, 0.25)
				d.lastRecv = recv
				d.activeSecs += dt
				if now.Sub(d.secAt) >= time.Second {
					d.history = append(d.history, d.speed)
					d.secAt = now
				}
				d.mu.Unlock()
			}
		}
	}()
	defer close(stop)
	conns := max(4, min(d.mgr.greed().MaxConns/4, 32))
	defer ra.dropSpill()
	for _, f := range files {
		if d.ctx.Err() != nil {
			return
		}
		if !zipSupported(f) {
			d.event("zip", "Skipped %s: it's encrypted or uses a compression method Glutton can't unpack", f.Name)
			continue
		}
		off, err := f.DataOffset()
		packed := int64(f.CompressedSize64)
		switch {
		case err != nil || packed == 0:
		case packed > 2<<20:
			err = ra.spillRange(off, packed, conns)
		default:
			err = ra.prefetch(off, packed, conns)
		}
		if err != nil {
			if d.ctx.Err() == nil {
				d.setError(fmt.Sprintf("couldn't fetch %s: %v", f.Name, err))
			}
			return
		}
		dst := safeJoin(outDir, f.Name)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			d.setError(err.Error())
			return
		}
		if err := extractZipFile(f, dst); err != nil {
			if d.ctx.Err() == nil {
				d.setError(fmt.Sprintf("couldn't unpack %s: %v", f.Name, err))
			}
			return
		}
		ra.drop(off, int64(f.CompressedSize64))
		ra.dropSpill()
		d.event("zip", "Extracted %s (%s)", f.Name, HumanBytes(float64(f.UncompressedSize64)))
	}
	d.mu.Lock()
	d.status = StatusDone
	d.finishedAt = time.Now()
	d.done.Store(total)
	d.speed = 0
	d.eventLocked("done", "Done: pulled %s out of a %s archive — skipped downloading %s", HumanBytes(float64(total)), HumanBytes(float64(ra.size)), HumanBytes(float64(max(ra.size-ra.fetched.Load(), 0))))
	d.mu.Unlock()
	d.mgr.markDirty()
	d.mgr.notifyDone(d)
}

func extractZipFile(f *zip.File, dst string) error {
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
	out.Close()
	if !f.Modified.IsZero() {
		os.Chtimes(dst, f.Modified, f.Modified)
	}
	return nil
}

func zipOpen(p string) (*zip.ReadCloser, error) { return zip.OpenReader(p) }
