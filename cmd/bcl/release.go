package main

import (
	"crypto/ed25519"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/oarkflow/bcl"
)

func runRelease(args []string) error {
	return runReleaseWithOutput(args, os.Stdout)
}

func runReleaseWithOutput(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: bcl release <keygen|pack|verify|unpack>")
	}
	switch args[0] {
	case "keygen":
		fs := flag.NewFlagSet("release keygen", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		privatePath := fs.String("private", "bcl-release.key", "private signing key output")
		publicPath := fs.String("public", "bcl-release.pub", "public verification key output")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return errors.New("release keygen takes no positional arguments")
		}
		if err := bcl.GenerateReleaseSigningKeyPair(*privatePath, *publicPath); err != nil {
			return err
		}
		fmt.Fprintf(out, "created private key %s and public key %s\n", *privatePath, *publicPath)
		return nil
	case "pack":
		fs := flag.NewFlagSet("release pack", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		privatePath := fs.String("key", "", "Ed25519 private signing key (PEM)")
		output := fs.String("out", "bcl-release.json", "signed bundle output")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *privatePath == "" {
			return errors.New("release pack requires -key")
		}
		project := "."
		if fs.NArg() > 1 {
			return errors.New("release pack accepts at most one project directory")
		}
		if fs.NArg() == 1 {
			project = fs.Arg(0)
		}
		private, err := bcl.ReadReleasePrivateKey(*privatePath)
		if err != nil {
			return err
		}
		bundle, err := bcl.BuildSignedReleaseBundle(project, private)
		if err != nil {
			return err
		}
		if err := bcl.WriteSignedReleaseBundle(*output, bundle); err != nil {
			return err
		}
		fmt.Fprintf(out, "signed release %s (%s)\n", bundle.Project, bundle.Digest)
		return nil
	case "verify":
		return runReleaseVerify(args[1:], out, false)
	case "unpack":
		return runReleaseVerify(args[1:], out, true)
	default:
		return fmt.Errorf("unknown release command %q (want keygen, pack, verify, or unpack)", args[0])
	}
}

func runReleaseVerify(args []string, out io.Writer, unpack bool) error {
	name := "release verify"
	if unpack {
		name = "release unpack"
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	keys := multiFlag{}
	fs.Var(&keys, "key", "trusted Ed25519 public key PEM (repeatable)")
	target := fs.String("to", "", "new extraction directory (unpack only)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if len(keys) == 0 {
		return errors.New(name + " requires at least one trusted -key")
	}
	if fs.NArg() != 1 {
		return errors.New(name + " requires one signed bundle file")
	}
	if unpack && *target == "" {
		return errors.New("release unpack requires -to")
	}
	bundle, err := bcl.ReadSignedReleaseBundle(fs.Arg(0))
	if err != nil {
		return err
	}
	trusted := make([]ed25519.PublicKey, 0, len(keys))
	for _, path := range keys {
		key, err := bcl.ReadReleasePublicKey(path)
		if err != nil {
			return fmt.Errorf("read trusted key %s: %w", path, err)
		}
		trusted = append(trusted, key)
	}
	if unpack {
		if err := bcl.ExtractSignedReleaseBundle(bundle, trusted, *target); err != nil {
			return err
		}
		fmt.Fprintf(out, "verified and extracted %s to %s\n", bundle.Digest, *target)
		return nil
	}
	if err := bcl.VerifySignedReleaseBundle(bundle, trusted); err != nil {
		return err
	}
	fmt.Fprintf(out, "verified release %s (%s)\n", bundle.Project, bundle.Digest)
	return nil
}
