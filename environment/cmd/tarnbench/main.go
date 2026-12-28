// Command tarnbench runs one TarnFS write-back benchmark round.
package main

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"math/rand"
	"os"
	"sort"
	"sync"
	"time"

	"tarnfs"
	"tarnfs/internal/blockdev"
)

type result struct {
	Function         string  `json:"function"`
	Seed             int64   `json:"seed"`
	Files            int     `json:"files"`
	FileBlocks       int     `json:"file_blocks"`
	Writers          int     `json:"writers"`
	WritesPerWriter  int     `json:"writes_per_writer"`
	FsyncEvery       int     `json:"fsync_every"`
	ElapsedNS        int64   `json:"elapsed_ns"`
	ConfirmedWrites  int64   `json:"confirmed_writes"`
	ConfirmedBytes   int64   `json:"confirmed_bytes"`
	ThroughputBps    float64 `json:"throughput_bytes_per_sec"`
	FsyncCalls       int64   `json:"fsync_calls"`
	FsyncP99NS       int64   `json:"fsync_p99_ns"`
	FsyncLatencies   []int64 `json:"fsync_latencies_ns"`
	DeviceWriteBytes int64   `json:"device_write_bytes"`
	DeviceSyncs      int64   `json:"device_syncs"`
	DeviceWrites     int64   `json:"device_writes"`
	WriteAmp         float64 `json:"write_amp"`
	VerifyOK         bool    `json:"verify_ok"`
	Error            string  `json:"error,omitempty"`
}

func pattern(f, l, writer, seq int) []byte {
	b := make([]byte, tarnfs.BlockSize)
	binary.LittleEndian.PutUint32(b[0:], uint32(f))
	binary.LittleEndian.PutUint32(b[4:], uint32(l))
	binary.LittleEndian.PutUint32(b[8:], uint32(writer))
	binary.LittleEndian.PutUint32(b[12:], uint32(seq))
	for i := 16; i < len(b); i++ {
		b[i] = byte((seq*31 + i*17 + f*13 + l*7 + writer*3) % 251)
	}
	return b
}

func p99(samples []int64) int64 {
	if len(samples) == 0 {
		return 0
	}
	cp := append([]int64(nil), samples...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	idx := int(math.Ceil(0.99*float64(len(cp)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

func run() (res result, runErr error) {
	image := flag.String("image", "tarnfs-bench.img", "scratch image path")
	seed := flag.Int64("seed", 1, "workload seed")
	files := flag.Int("files", 64, "workload files")
	fileBlocks := flag.Int("file-blocks", 16, "blocks per workload file")
	writers := flag.Int("writers", 24, "concurrent writer goroutines")
	writes := flag.Int("writes", 64, "writes per writer")
	fsyncEvery := flag.Int("fsync-every", 16, "Fsync after every N writes of a writer")
	fillers := flag.Int("fillers", 800, "extra one-block filler files")
	imageBytes := flag.Int64("image-bytes", 1<<30, "image size in bytes")
	jsonOut := flag.String("json", "", "optional result JSON path")
	flag.Parse()

	res = result{Function: "writeback", Seed: *seed, Files: *files, FileBlocks: *fileBlocks,
		Writers: *writers, WritesPerWriter: *writes, FsyncEvery: *fsyncEvery}
	fail := func(err error) (result, error) {
		res.Error = err.Error()
		return res, err
	}
	if *files < 1 || *files > 99 || *fileBlocks < 1 || *fileBlocks > 16 || *writes < *fsyncEvery {
		return fail(errors.New("invalid benchmark dimensions"))
	}
	if *writes%*fsyncEvery != 0 {
		return fail(errors.New("writes must be a multiple of fsync-every"))
	}
	os.Remove(*image)
	dev, err := blockdev.Create(*image, *imageBytes)
	if err != nil {
		return fail(err)
	}
	defer func() {
		os.Remove(*image)
		if jsonOut != nil && *jsonOut != "" {
			raw, _ := json.Marshal(res)
			os.WriteFile(*jsonOut, append(raw, 10), 0o644)
		}
		fmt.Println(string(mustJSON(res)))
	}()
	if err := tarnfs.Format(dev); err != nil {
		return fail(err)
	}
	fs, err := tarnfs.Mount(dev)
	if err != nil {
		return fail(err)
	}
	names := make([]string, *files)
	handles := make([]*tarnfs.File, *files)
	for f := 0; f < *files; f++ {
		names[f] = fmt.Sprintf("w%02d", f)
		if err := fs.Create(names[f]); err != nil {
			return fail(err)
		}
		h, err := fs.Open(names[f])
		if err != nil {
			return fail(err)
		}
		handles[f] = h
	}
	for i := 0; i < *fillers; i++ {
		if err := fs.Create(fmt.Sprintf("f%03d", i)); err != nil {
			return fail(err)
		}
	}
	// Interleave block writes across files so each file's extents are scattered.
	fillerPerRound := (*fillers + *fileBlocks - 1) / *fileBlocks
	for r := 0; r < *fileBlocks; r++ {
		for f := 0; f < *files; f++ {
			l := (r + f) % *fileBlocks
			if _, err := handles[f].WriteAt(pattern(f, l, 0, 0), int64(l)*tarnfs.BlockSize); err != nil {
				return fail(err)
			}
		}
		for k := 0; k < fillerPerRound; k++ {
			idx := r*fillerPerRound + k
			if idx >= *fillers {
				break
			}
			filler, err := fs.Open(fmt.Sprintf("f%03d", idx))
			if err != nil {
				return fail(err)
			}
			if _, err := filler.WriteAt(pattern(1000+idx, 0, 0, 0), 0); err != nil {
				return fail(err)
			}
			filler.Close()
		}
	}
	if err := fs.Sync(); err != nil {
		return fail(err)
	}

	expected := make([][][]byte, *files)
	for f := 0; f < *files; f++ {
		expected[f] = make([][]byte, *fileBlocks)
		for l := 0; l < *fileBlocks; l++ {
			expected[f][l] = pattern(f, l, 0, 0)
		}
	}
	var expMu sync.Mutex
	var latMu sync.Mutex
	var latencies []int64
	var confirmed int64
	var failErr error
	var wg sync.WaitGroup
	dev.ResetCounters()
	start := time.Now()
	for w := 0; w < *writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(*seed*1000 + int64(w) + 1))
			for i := 0; i < *writes; i++ {
				f := rng.Intn(*files)
				l := rng.Intn(*fileBlocks)
				data := pattern(f, l, w+1, i+1)
				expMu.Lock()
				_, werr := handles[f].WriteAt(data, int64(l)*tarnfs.BlockSize)
				if werr == nil {
					expected[f][l] = data
				}
				expMu.Unlock()
				if werr != nil {
					latMu.Lock()
					if failErr == nil {
						failErr = werr
					}
					latMu.Unlock()
					return
				}
				if (i+1)%*fsyncEvery == 0 {
					t0 := time.Now()
					ferr := handles[f].Fsync()
					d := time.Since(t0).Nanoseconds()
					latMu.Lock()
					latencies = append(latencies, d)
					if ferr == nil {
						confirmed += int64(*fsyncEvery) * tarnfs.BlockSize
					} else if failErr == nil {
						failErr = ferr
					}
					latMu.Unlock()
					if ferr != nil {
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()
	elapsed := time.Since(start).Nanoseconds()
	if failErr != nil {
		return fail(failErr)
	}
	if err := fs.Sync(); err != nil {
		return fail(err)
	}
	counters := dev.Counters()
	writeBytes := counters.WriteBytes
	if err := fs.Close(); err != nil {
		return fail(err)
	}

	dev2, err := blockdev.Open(*image)
	if err != nil {
		return fail(err)
	}
	fs2, err := tarnfs.Mount(dev2)
	if err != nil {
		return fail(err)
	}
	got := make([]byte, tarnfs.BlockSize)
	for f := 0; f < *files; f++ {
		fh, err := fs2.Open(names[f])
		if err != nil {
			return fail(err)
		}
		for l := 0; l < *fileBlocks; l++ {
			n, rerr := fh.ReadAt(got, int64(l)*tarnfs.BlockSize)
			if n != tarnfs.BlockSize || rerr != nil {
				return fail(fmt.Errorf("verify read %s block %d: n=%d err=%v", names[f], l, n, rerr))
			}
			if string(got) != string(expected[f][l]) {
				return fail(fmt.Errorf("verify mismatch %s block %d", names[f], l))
			}
		}
	}
	if err := fs2.Close(); err != nil {
		return fail(err)
	}

	res.ElapsedNS = elapsed
	res.ConfirmedWrites = confirmed / tarnfs.BlockSize
	res.ConfirmedBytes = confirmed
	res.ThroughputBps = float64(confirmed) * 1e9 / float64(elapsed)
	res.FsyncCalls = int64(len(latencies))
	res.FsyncP99NS = p99(latencies)
	res.FsyncLatencies = latencies
	res.DeviceWriteBytes = writeBytes
	res.DeviceSyncs = counters.Syncs
	res.DeviceWrites = counters.WriteOps
	res.WriteAmp = float64(writeBytes) / float64(confirmed)
	res.VerifyOK = true
	return res, nil
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return b
}

func main() {
	res, err := run()
	if err != nil {
		fmt.Fprintln(os.Stderr, "tarnbench:", err)
		os.Exit(1)
	}
	if !res.VerifyOK {
		os.Exit(1)
	}
}
