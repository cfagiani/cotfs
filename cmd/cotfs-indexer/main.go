package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cfagiani/cotfs/internal/app/indexer"
	"github.com/cfagiani/cotfs/internal/pkg/db"
)

var progName = filepath.Base(os.Args[0])

// dirFlag collects repeated -scanDir flags.
type dirFlag []string

func main() {
	log.SetFlags(0)
	log.SetPrefix(progName + ": ")

	var scanDirectories dirFlag
	flag.Var(&scanDirectories, "scanDir", "Directory to scan for existing files. Can be repeated.")
	configPath := flag.String("config", "", "JSON file mapping file extensions to tags. Defaults to the built-in mapping.")
	flag.Usage = usage
	flag.Parse()

	if len(scanDirectories) == 0 || flag.NArg() != 1 {
		usage()
		os.Exit(2)
	}
	metadataPath := flag.Arg(0)

	extensionToTagMap := indexer.DefaultExtensionToTagMap
	if *configPath != "" {
		var err error
		extensionToTagMap, err = indexer.LoadTagRules(*configPath)
		if err != nil {
			log.Fatal(err)
		}
	}

	// All scans share a single database connection pool; db.Open serializes
	// access so concurrent scans are safe.
	database, err := db.Open(metadataPath)
	if err != nil {
		log.Fatal(err)
	}
	defer database.Close()

	var failed atomic.Bool
	var wg sync.WaitGroup
	for _, dir := range scanDirectories {
		wg.Add(1)
		go func(dir string) {
			defer wg.Done()
			if err := indexer.IndexPath(database, dir, extensionToTagMap); err != nil {
				log.Printf("could not index %s: %v", dir, err)
				failed.Store(true)
			}
		}(dir)
	}
	wg.Wait()
	if failed.Load() {
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, "Usage of %s:\n", progName)
	fmt.Fprintf(os.Stderr, "  %s [-config file] [-scanDir dir]... <metadataFile>\n", progName)
	flag.PrintDefaults()
}

func (i *dirFlag) String() string {
	return strings.Join(*i, ",")
}

func (i *dirFlag) Set(value string) error {
	*i = append(*i, value)
	return nil
}
