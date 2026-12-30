// signupdate writes update.json for a release, or makes the key it is signed with.
//
//	go run ./tools/signupdate -newkey <file>
//	go run ./tools/signupdate -key <file> -version 1.4.0 -bundle dist/opens1_wifi_ota_v1.4.0.tar.gz -out dist
//
// The key file never goes into the repository. Without it no printer takes an update from a
// release any more, so keep a copy in a safe place.
package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"opens1/updatefile"
)

func main() {
	newKey := flag.String("newkey", "", "make a new key and write it to this file")
	keyFile := flag.String("key", "", "the key to sign with")
	version := flag.String("version", "", "the version")
	bundle := flag.String("bundle", "", "the bundle for printers that run Open S1")
	changelog := flag.String("changelog", "CHANGELOG.md", "the changelog")
	out := flag.String("out", "dist", "folder for "+updatefile.Name)
	flag.Parse()
	var err error
	if *newKey != "" {
		err = makeKey(*newKey)
	} else {
		err = sign(*keyFile, *version, *bundle, *changelog, *out)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "signupdate:", err)
		os.Exit(1)
	}
}

func makeKey(path string) error {
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600) // never over an older key
	if err != nil {
		return err
	}
	if _, err = fmt.Fprintln(f, base64.StdEncoding.EncodeToString(key.Seed())); err == nil {
		err = f.Close()
	}
	if err != nil {
		return err
	}
	fmt.Println("The key is written. Put this line into updatefile/key.pub:")
	fmt.Println(base64.StdEncoding.EncodeToString(pub))
	return nil
}

func sign(keyFile, version, bundle, changelog, out string) error {
	raw, err := os.ReadFile(keyFile)
	if err != nil {
		return err
	}
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return fmt.Errorf("%s is not a key", filepath.Base(keyFile))
	}
	key := ed25519.NewKeyFromSeed(seed)
	pub, err := updatefile.PublicKey()
	if err != nil {
		return err
	}
	if !bytes.Equal(pub, key.Public().(ed25519.PublicKey)) {
		return fmt.Errorf("the key does not belong to updatefile/key.pub: no printer would take the update")
	}
	data, err := os.ReadFile(bundle)
	if err != nil {
		return err
	}
	md, err := os.ReadFile(changelog)
	if err != nil {
		return err
	}
	changes := updatefile.Changelog(string(md), 12)
	if len(changes) == 0 || changes[0].Version != version {
		return fmt.Errorf("the changelog does not begin with version %s", version)
	}
	sum := sha256.Sum256(data)
	r := updatefile.Release{Version: version, Date: changes[0].Date, File: filepath.Base(bundle), Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), Changes: changes}
	text, err := updatefile.Seal(r, key)
	if err != nil {
		return err
	}
	if _, err := updatefile.Open(text, pub); err != nil {
		return err
	}
	fmt.Printf("Signed %s: version %s, %d bytes\n", updatefile.Name, version, len(data))
	return os.WriteFile(filepath.Join(out, updatefile.Name), append(text, '\n'), 0644)
}
