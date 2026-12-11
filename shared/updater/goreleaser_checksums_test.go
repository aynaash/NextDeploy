package updater

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

// goreleaserTestChecksum is the checksum section of .goreleaser.yml.
type goreleaserTestChecksum struct {
	NameTemplate string `yaml:"name_template"`
	Disable      bool   `yaml:"disable"`
}

// goreleaserTestConfig is the part of .goreleaser.yml the test reads.
type goreleaserTestConfig struct {
	Checksum goreleaserTestChecksum `yaml:"checksum"`
}

// TestGoReleaserPublishesChecksums guards the release side of the fail-closed
// update: every update now refuses without checksums.txt, so the release
// config must keep publishing it under exactly that name, and must not
// disable the checksum step.
func TestGoReleaserPublishesChecksums(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", ".goreleaser.yml"))
	if err != nil {
		t.Fatal(err)
	}

	var cfg goreleaserTestConfig

	err = yaml.Unmarshal(data, &cfg)
	if err != nil {
		t.Fatal(err)
	}

	if cfg.Checksum.NameTemplate != "checksums.txt" || cfg.Checksum.Disable {
		t.Fatalf("checksum = %+v: releases must publish checksums.txt, or every update refuses", cfg.Checksum)
	}
}
