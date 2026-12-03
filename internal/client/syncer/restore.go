package syncer

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	api "go.pabu.dev/gamesync/internal/ogen"
	"go.pabu.dev/packer"
	"lukechampine.com/blake3"

	"github.com/klauspost/compress/zstd"
)

type puller struct {
	client           *api.Client
	decoder          *zstd.Decoder
	p                *packer.Packager
	f                *os.File
	bufGet           []byte
	bufDecode        []byte
	fileBytesWritten int64
}

func (s *syncer) Restore(snapshotID int64, currentFilePaths map[string]struct{}) (err error) {

	snapshot, err := s.client.GetSnapshot(context.Background(), api.GetSnapshotParams{
		UserID:     s.conf.Server.UserID,
		RepoName:   s.profile.RepoName,
		BranchName: s.profile.BranchName,
		SnapshotID: snapshotID,
	})
	if err != nil {
		return fmt.Errorf("getting snapshot: %w", err)
	}

	// we can add one puller which is only used if there is one chunk in the file
	// this is to reuse the decoder and reduce allocations. (when goroutines are added)

	// if it errors anywhere in the loop. then the sync will not be up to date. if it errors there
	// should be a defer which restores its state the the previous snapshot.
	for _, f := range snapshot.Files {
		// currently only downloads the chunks. needs to also create the files from the chunks
		// when checking if the files exists, it will just delete it and write a new one for now.
		// until there is a state which stores the current chunk hash, size and modtime, which
		// can be used to quickly check if it has changed.
		//
		// when it writes the chunk, it needs to write the chunk and also append to the file.
		// if the chunk already exists, it just needs to append to the file.

		filePath := filepath.Join(s.profile.Dir, f.Path)

		fmt.Printf("\nwriting to: %s\n%s\n", filePath, f.Hash)

		dir := filepath.Dir(filePath)
		if err = os.MkdirAll(dir, 0775); err != nil {
			return fmt.Errorf("creating dir: %w", err)
		}

		if len(f.ChunkHashes) == 0 {
			if fi, err := os.OpenFile(filePath, os.O_CREATE, 0664); err != nil {
				return fmt.Errorf("creating empty file: %w", err)
			} else if err := fi.Close(); err != nil {
				return fmt.Errorf("closing empty file: %w", err)
			}
			
			fmt.Println("created emtpy file:", filePath)
			continue
		}

		fi, err := os.OpenFile(filePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0664)
		if err != nil {
			return fmt.Errorf("opening file: %w", err)
		}

		decoder, err := zstd.NewReader(nil)
		if err != nil {
			return fmt.Errorf("initializing zstd decoder: %w", err)
		}

		puller := puller{
			client:    s.client,
			p:         s.p,
			f:         fi,
			decoder:   decoder,
			bufGet:    make([]byte, 128<<10),
			bufDecode: make([]byte, 0, 128<<10), // decoder appends
		}

		for _, chunkHash := range f.ChunkHashes {
			chunkHashHex, err := hex.DecodeString(chunkHash)
			if err != nil {
				return fmt.Errorf("decoding chunk hash: %w", err)
			}

			if err := puller.PullChunk(chunkHashHex); err != nil {
				return fmt.Errorf("pulling chunk for file '%s', chunk '%s': %w", filePath, chunkHash, err)
			}
		}

		delete(currentFilePaths, filePath)
	}

	return cleanUp(currentFilePaths)
}

func (p *puller) PullChunk(chunkHash []byte) error {

	existsLocaly := false

	chunk, err := p.p.Get(chunkHash, p.bufGet)
	if errors.Is(err, packer.ErrChunkNotFound) {

		remoteReader, err := p.client.GetChunk(context.Background(), api.GetChunkParams{ChunkHash: hex.EncodeToString(chunkHash)})
		if err != nil {
			return fmt.Errorf("failed getting chunk: %w", err)
		}

		var bytesRead int
		for {
			n, err := remoteReader.Read(p.bufGet[bytesRead-1:])
			if errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				return fmt.Errorf("reading from remote reader: %w", err)
			}
			bytesRead += n
		}
		chunk = p.bufGet[:bytesRead]

	} else if err == nil {
		existsLocaly = true
	} else {
		return fmt.Errorf("getting local chunk: %w", err)
	}

	chunkDecoded, err := p.decoder.DecodeAll(chunk, p.bufDecode)
	if err != nil {
		return fmt.Errorf("decoding chunk: %w", err)
	}
	receivedHash := blake3.Sum256(chunkDecoded)

	if !slices.Equal(chunkHash, receivedHash[:]) {
		return fmt.Errorf("hash missmatch")
	}

	if !existsLocaly {
		pctx, _ := context.WithDeadline(context.TODO(), time.Now().Add(time.Duration(time.Millisecond*50)))

		p.p.Put(pctx, chunkHash, chunk)
	}

	for p.fileBytesWritten != int64(len(chunkDecoded)) {
		n, err := p.f.WriteAt(chunkDecoded, p.fileBytesWritten)
		if err != nil {
			return fmt.Errorf("writing decoded chunk to file: %w", err)
		}
		p.fileBytesWritten += int64(n)
	}

	fmt.Println("Downloaded:", chunkHash)

	return nil
}

func cleanUp(deleteFiles map[string]struct{}) error {
	for path := range deleteFiles {
		if err := os.Remove(path); err != nil {
			return fmt.Errorf("removing file: %w", err)
		}
		dir := filepath.Dir(path)
		if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("removing empty dir: %w", err)
		}
	}
	return nil
}
