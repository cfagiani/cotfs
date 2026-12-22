package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/cfagiani/cotfs/internal/app/cotfs"
	"github.com/cfagiani/cotfs/internal/pkg/storage"
)

var progName = filepath.Base(os.Args[0])

func main() {
	log.SetFlags(0)
	log.SetPrefix(progName + ": ")

	flag.Usage = usage
	flag.Parse()

	if flag.NArg() != 2 {
		usage()
		os.Exit(2)
	}
	metadataPath := flag.Arg(0)
	mountpoint := flag.Arg(1)
	if err := cotfs.Mount(metadataPath, mountpoint, storage.LocalFileStorage{}); err != nil {
		log.Fatal(err)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, "Usage of %s:\n", progName)
	fmt.Fprintf(os.Stderr, "  %s <metadataFile> <mountPoint>\n", progName)
	flag.PrintDefaults()
}
