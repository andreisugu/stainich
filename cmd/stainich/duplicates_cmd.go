package main

// find-duplicates is the offline half of perceptual dedupe: it fills the
// difference hashes the server stores on upload for whatever a library already
// held, then runs both near-duplicate screens and records the groups the dedupe
// screen reads.
//
// The hash source is the thumbnail cache, never the originals. A 250px tile is
// already on disk for anything whose grid has been viewed, so hashing a large
// library costs one JPEG decode per photo and zero WebDAV reads; the images that
// were never rendered are reported as unhashed instead of being fetched.

import (
	"flag"
	"fmt"
	"image/jpeg"
	"io"
	"log"
	"os"
	"strings"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/dedup"
	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/store"
)

// runFindDuplicates implements `stainich find-duplicates`.
func runFindDuplicates(args []string) error {
	fs := flag.NewFlagSet("find-duplicates", flag.ExitOnError)
	configPath := fs.String("config", "/etc/stainich/config.yml", "path to config.yml")
	dataDir := fs.String("data-dir", "", "override the data directory from config")
	hamming := fs.Int("hamming", dedup.DefaultMaxHamming,
		"bit distance under which two dHashes count as the same picture")
	clipCosine := fs.Float64("clip-cosine", 0.97,
		"cosine similarity at which two CLIP embeddings count as the same picture")
	hashCache := fs.Bool("hash-cache", true, "hash cached thumbnails before grouping (no originals are read)")
	batch := fs.Int("batch", 500, "assets to hash per chunk")
	fs.Parse(args)

	if *hamming < 0 || *hamming > 7 {
		// Above seven the multi-index prefilter stops being exact: the screen is
		// best-effort there, so the threshold is refused rather than silently
		// weakening recall.
		return fmt.Errorf("find-duplicates: --hamming %d is outside 0-7", *hamming)
	}
	if *clipCosine <= 0 || *clipCosine > 1 {
		return fmt.Errorf("find-duplicates: --clip-cosine %g is outside (0, 1]", *clipCosine)
	}

	dir, err := resolveDataDir(*dataDir, *configPath)
	if err != nil {
		return err
	}
	cfg, _, err := loadConfig(*configPath, "")
	if err != nil {
		if strings.TrimSpace(*dataDir) == "" {
			return err
		}
		// An explicit --data-dir is enough: the config only contributes the data
		// directory, so an unreadable one must not block a run asked for by
		// hand.
		cfg = &config.Config{DataDir: dir}
	}
	cfg.DataDir = dir

	st, err := openStore(cfg)
	if err != nil {
		return err
	}
	defer st.Close()

	users, err := st.ListUsers()
	if err != nil {
		return err
	}

	hashed := 0
	if *hashCache {
		thumbs := media.NewThumbCache(cfg.ThumbsDir())
		for _, user := range users {
			if user.DeletedAt != nil {
				continue
			}
			n, err := hashCachedThumbnails(st, thumbs, user.ID, *batch)
			if err != nil {
				return err
			}
			hashed += n
		}
	}

	scanned := 0
	groupsFound := 0
	assetsGrouped := 0
	for _, user := range users {
		if user.DeletedAt != nil {
			continue
		}
		scanned++
		groups, assets, err := st.ComputeDuplicateGroups(user.ID, *hamming, float32(*clipCosine))
		if err != nil {
			return err
		}
		groupsFound += groups
		assetsGrouped += assets
	}
	return printJSON(map[string]any{
		"users":  scanned,
		"hashed": hashed,
		"groups": groupsFound,
		"assets": assetsGrouped,
	})
}

// hashCachedThumbnails walks one owner's unhashed images in keyset batches and
// records the difference hash of every cached 250px tile it finds. It returns how
// many hashes it stored.
func hashCachedThumbnails(st *store.Store, thumbs *media.ThumbCache, ownerID string, batch int) (int, error) {
	hashed := 0
	cursor := ""
	for {
		ids, err := st.ListUnhashedAssetIDs(ownerID, cursor, batch)
		if err != nil {
			return hashed, err
		}
		if len(ids) == 0 {
			return hashed, nil
		}
		for _, id := range ids {
			cursor = id
			file, ok := thumbs.Exists(id, "thumbnail")
			if !ok {
				// No tile yet: the grid has never asked for this photo. Fetching
				// the original to hash it is exactly the network cost this
				// command exists to avoid, so the asset stays unhashed until
				// something renders it.
				continue
			}
			hash, ok, err := hashThumbnailFile(file)
			if err != nil {
				log.Printf("find-duplicates: %s: %v", id, err)
				continue
			}
			if !ok {
				// A blank tile hashes to what every blank tile hashes to, so
				// storing it would group unrelated blanks together.
				continue
			}
			if err := st.UpsertAssetDHash(ownerID, id, hash); err != nil {
				return hashed, err
			}
			hashed++
		}
	}
}

// hashThumbnailFile decodes one cached tile and returns its difference hash. A
// tile that cannot be decoded is reported so a caller can log it and move on.
func hashThumbnailFile(path string) (uint64, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false, err
	}
	defer f.Close()
	img, err := jpeg.Decode(io.LimitReader(f, 16<<20))
	if err != nil {
		return 0, false, fmt.Errorf("decode thumbnail: %w", err)
	}
	hash, ok := dedup.DHash64(img)
	return hash, ok, nil
}
