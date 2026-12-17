package snapshoter

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"go.pabu.dev/gamesync/internal/client/stater"
	api "go.pabu.dev/gamesync/internal/ogen"
	"go.pabu.dev/packer"

	"github.com/klauspost/compress/zstd"
	"github.com/schollz/progressbar/v3"
	"go.pabu.dev/fastcdc"
	"golang.org/x/sync/errgroup"
	"lukechampine.com/blake3"
)

var chunkFilePool = sync.Pool{
	New: func() any { return new(poolData)},
}

type poolData struct {
	chunker *fastcdc.Chunker
	encoder *zstd.Encoder
	buf     []byte
	created bool
}

// handles the generation of chunks
//
// any chunks created will be in ChunkDir
type chunkGen struct {
	bar *progressbar.ProgressBar
	totalFileCount int64
	totalFilesProcessed int64
	Info chunkGenInfo
	pkgr *packer.Packager
}

type chunkGenInfo struct {
	chunkCreated atomic.Int64
	chunkSkipped atomic.Int64
}
func (cgi *chunkGenInfo) Created() int64 { return cgi.chunkCreated.Load() }
func (cgi *chunkGenInfo) Skipped() int64 { return cgi.chunkSkipped.Load() }
func (cgi *chunkGenInfo) Print() {
	fmt.Printf("New created chunks: %d, Already existing chunks: %d\n", cgi.Created(),  cgi.Skipped())
}



// contains the path, hashes and error obtained when chunking file
type FileResults struct {
	Hash   string
	Path   string
	Hashes []string
	State  stater.FileState
	Err    error
}

type ChunkStream struct {
	Ch  <-chan FileResults
	err error
}

func (s *ChunkStream) Err() error {
	return s.err
}

// used to generate chunks
//
// remember to exit chunkGen and to not reuse the struct after exit
func NewChunkGen(pkgr *packer.Packager) *chunkGen {
	return &chunkGen{pkgr: pkgr}
}

// exits bar
func (cg *chunkGen) exit() error {
	if cg.bar == nil {
		return nil
	}
	err := cg.bar.Exit()
	cg.bar = nil
	fmt.Println()
	return err
}

func (cg *chunkGen) initBar(repoDir string) error {
	if cg.bar != nil {
		return fmt.Errorf("bar is not nil, Exit or Finish chunkGen")
	}

	totalSize, totalFileCount, err := dirInfo(repoDir)
	if err != nil {
		return err
	}
	cg.totalFileCount = totalFileCount

	cg.bar = progressbar.NewOptions64(totalSize,
		progressbar.OptionSetDescription(fmt.Sprintf("[0/%d] Starting chunking...", cg.totalFileCount)),
		progressbar.OptionShowCount(),
		progressbar.OptionShowBytes(true),
		progressbar.OptionUseIECUnits(true),
	)

	return nil
}

// increases counter
func (cg *chunkGen) ProcessedFile() {
	if cg.bar == nil {
		return
	}
	cg.totalFilesProcessed++
	cg.bar.Describe(fmt.Sprintf("[%d/%d] Chunking files", cg.totalFilesProcessed, cg.totalFileCount))
}

// Chunks all files in repoDir. Loop through the stream with ChunkStream.Ch
//
// During the loop check each FileResult error
// and after the loop, check any errors with ChunkStream.Err()
func (cg *chunkGen) ChunkFilesInDir(ctx context.Context, root string) (*ChunkStream, error) {

	if info, err := os.Stat(root); err != nil {
		return nil, fmt.Errorf("cannot access root dir: %w", err)
	} else if !info.IsDir() {
		return nil, fmt.Errorf("root is not a dir: %s", root)
	}

	if err := cg.initBar(root); err != nil {
		return nil, fmt.Errorf("initializing bar: %w", err)
	}

	if cg.totalFileCount == 0 {
		emptyCh := make(chan FileResults)
		close(emptyCh)
		return &ChunkStream{Ch: emptyCh, err: nil}, nil
	}

	limit := 1
	g := errgroup.Group{}
	g.SetLimit(limit)

	out := make(chan FileResults, limit*2)
	stream := &ChunkStream{Ch: out}

	go func() {
		defer close(out)
		defer func() { _ = cg.exit() }()

		walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if d.IsDir() {
				return nil
			}
			g.Go(func() error {
				fileHash, hashes, fileState, chunkErr := cg.chunkFile(path)

				relPath, relErr := filepath.Rel(root, path)

				err := errors.Join(chunkErr, relErr)

				select {
				case out <- FileResults{
					Path: relPath,
					Hash: fileHash,
					Hashes: hashes,
					State: fileState,
					Err: err,
				}:
				case <-ctx.Done():
				}

				return nil
			})
			return nil
		})

		if walkErr != nil {
			stream.err = fmt.Errorf("dir traversal failed: %w", walkErr)
			return
		}

		cg.ProcessedFile()

		_ = g.Wait()
	}()

	return stream, nil
}

// returns file hash and slice of the chunk hashes (including already existing) and the fileState.
func (cg *chunkGen) chunkFile(path string) (string, []string, stater.FileState, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", nil, stater.FileState{}, err
	}
	defer func() {
		_ = f.Close()
	}()

	r := progressbar.NewReader(f, cg.bar)

	pd := chunkFilePool.Get().(*poolData)
	if pd.created == false {
		enc, err := zstd.NewWriter(nil)
		if err != nil {
			return "", nil, stater.FileState{}, fmt.Errorf("initializing zstd encoder: %w", err)
		}
		pd.encoder = enc
		pd.chunker = fastcdc.New(nil)
		pd.buf = make([]byte, 256<<10)
		pd.created = true
	}

	defer chunkFilePool.Put(pd)

	pd.chunker.Reset(&r)

	fileHash := blake3.New(32, nil)

	var chunkHashes []string

	for chunkCount := 0; ; chunkCount++ {
		chunk, err := pd.chunker.Next()
		if err == io.EOF {
			break
		} else if err != nil {
			return "", nil,stater.FileState{}, err
		}

		hashBytes := blake3.Sum256(chunk)
		hashHex := hex.EncodeToString(hashBytes[:])

		if _, err = fileHash.Write(hashBytes[:]); err != nil {
			return "", nil, stater.FileState{}, fmt.Errorf("hashing chunk to form file hash: %w", err)
		}
		chunkHashes = append(chunkHashes, hashHex)

		// compresses chunk before putting it into pkgr
		encodedChunk := pd.encoder.EncodeAll(chunk, pd.buf)

		ctx, cancel := context.WithDeadline(context.TODO(), time.Now().Add(time.Duration(time.Millisecond*20)))
		defer cancel()
		if err := cg.pkgr.Put(ctx, hashBytes[:], encodedChunk); err != nil {
			return "", nil, stater.FileState{}, fmt.Errorf("putting chunk: %w", err)
		}

		cg.Info.chunkCreated.Add(1)
	}

	stat, err := f.Stat()
	if err != nil {
		return "", nil, stater.FileState{}, err
	}
	fileState := stater.FileState{
		ModTime: stat.ModTime().Unix(),
		Size: stat.Size(),
	}

	return hex.EncodeToString(fileHash.Sum(nil)), chunkHashes, fileState, nil
}



func PrintFileResultsErrors(result []FileResults) {
	for _, r := range result {
		if r.Err == nil {
			continue
		}
		fmt.Fprintf(os.Stderr, "Error chunking file path: %s, err: %v\n", r.Path, r.Err)
	}
}

func (cg *chunkGen) ChunkFilesInDirSlice(ctx context.Context, repoDir string) ([]FileResults, error) {
	stream, err := cg.ChunkFilesInDir(ctx, repoDir)
	if err != nil {
		return nil, err
	}

	s := []FileResults{}

	for fr := range stream.Ch {
		if fr.Err != nil {
			return nil, fmt.Errorf("chunk '%s': %w", fr.Hash, fr.Err)
		}
		if fr.Hash == "" {
			return nil, fmt.Errorf("file hash is empty: %s", fr.Path)
		}
		s = append(s, fr)
		cg.ProcessedFile()
	}
	if err := stream.Err(); err != nil {
		return nil, fmt.Errorf("stream system error: %w", err)
	}

	return s, nil
}

func (cg *chunkGen) ChunkFilesInDirApiFile(ctx context.Context, repoDir string) ([]api.File, error) {
	stream, err := cg.ChunkFilesInDir(ctx, repoDir)
	if err != nil {
		return nil, err
	}

	s := []api.File{}

	for fr := range stream.Ch {
		if fr.Err != nil {
			return nil, fmt.Errorf("chunk '%s': %w", fr.Hash, fr.Err)
		}
		if fr.Hash == "" {
			return nil, fmt.Errorf("file hash is empty: %s", fr.Path)
		}
		s = append(s, api.File{
			ChunkHashes: fr.Hashes,
			Hash:        fr.Hash,
			Path:        fr.Path,
		})
		cg.ProcessedFile()
	}
	if err := stream.Err(); err != nil {
		return nil, fmt.Errorf("stream system error: %w", err)
	}

	return s, nil
}



func dirInfo(dir string) (totalSize int64, fileCount int64, err error) {
	if err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		totalSize += info.Size()
		fileCount++
		
		return nil
	}); err != nil {
		return 0, 0, err
	}

	return totalSize, fileCount, nil
}
