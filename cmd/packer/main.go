// Command packer exposes the verification interface required by ncp-pack-policy/1:
//
//	packer --print-infohash <file.torrent>   # prints the 64-char lowercase InfoHash
//	packer --verify <file.torrent>           # validates info, InfoHash and piece layers
//
// --print-infohash also reads the torrent from stdin when no file argument is given.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/NodeStoneDev/magneticflux/internal/packer"
)

func main() {
	printHash := flag.Bool("print-infohash", false, "print the v2 InfoHash of a torrent (file argument or stdin)")
	verifyPath := flag.String("verify", "", "verify a torrent: rebuild info, check InfoHash and piece layers")
	flag.Parse()

	switch {
	case *printHash && *verifyPath != "":
		fail("--print-infohash and --verify cannot be combined")
	case *printHash:
		if flag.NArg() > 1 {
			fail("--print-infohash accepts at most one torrent file")
		}
		data, err := readInput(flag.Args())
		if err != nil {
			fail(err.Error())
		}
		hash, err := packer.InfoHashFromTorrent(data)
		if err != nil {
			fail(err.Error())
		}
		fmt.Println(hash)
	case *verifyPath != "":
		data, err := os.ReadFile(*verifyPath)
		if err != nil {
			fail(err.Error())
		}
		verified, err := packer.VerifyTorrent(data)
		if err != nil {
			fail(fmt.Sprintf("FAIL: %v", err))
		}
		fmt.Printf("ok %s\n", verified.InfoHashV2)
	default:
		flag.Usage()
		os.Exit(2)
	}
}

func readInput(args []string) ([]byte, error) {
	if len(args) == 1 {
		return os.ReadFile(args[0])
	}
	return io.ReadAll(os.Stdin)
}

func fail(msg string) {
	fmt.Fprintln(os.Stderr, msg)
	os.Exit(1)
}
