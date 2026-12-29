package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

type repositorySeeds struct {
	Repositories []repository `json:"repositories"`
}

// readRepositorySeeds reads optional repository records mounted outside the service image.
// A missing file means the service starts with no seed data.
func readRepositorySeeds(path string, defaultTimeoutSeconds int, defaultTimeoutMode string) ([]repository, error) {
	seedFile := filepath.Clean(path)
	data, err := os.ReadFile(seedFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var raw repositorySeeds
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	err = d.Decode(&raw)
	if err != nil {
		return nil, err
	}
	if err = d.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("seed file must contain one JSON object")
	}
	seen := map[string]bool{}
	for i := range raw.Repositories {
		source := &raw.Repositories[i]
		if !repositoryName.MatchString(source.Name) {
			return nil, fmt.Errorf("repository %d has an invalid name %q", i+1, source.Name)
		}
		if seen[source.Name] {
			return nil, fmt.Errorf("repository %q is listed twice", source.Name)
		}
		seen[source.Name] = true
		approve := source.ApprovePublish
		var timeoutSeconds *int
		if source.TimeoutSeconds != 0 {
			v := source.TimeoutSeconds
			timeoutSeconds = &v
		}
		input := repositoryInput{
			Kind: source.Kind, URL: source.URL, DefaultBranch: source.DefaultBranch,
			Instance: source.Instance, Namespace: source.Namespace, RemoteID: source.RemoteID,
			SetupCommand: source.SetupCommand, TimeoutSeconds: timeoutSeconds, TimeoutMode: source.TimeoutMode,
			ApprovePublish: &approve, Credential: source.Credential,
		}
		repo, validateErr := input.repository(source.Name, false, defaultTimeoutSeconds, defaultTimeoutMode)
		if validateErr != nil {
			return nil, fmt.Errorf("repository %q: %w", source.Name, validateErr)
		}
		if repo.Credential != "none" {
			return nil, fmt.Errorf("repository %q: a seed cannot contain a credential", source.Name)
		}
		raw.Repositories[i] = repo
	}
	return raw.Repositories, nil
}

// seedUntilDone adds externally supplied repositories, and keeps trying until the blob store answers.
func (s *service) seedUntilDone(ctx context.Context, repositories []repository) {
	for {
		err := s.seedRepositories(ctx, repositories)
		if err == nil {
			return
		}
		s.log.Warn("adding the demo repositories failed; trying again", "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.cfg.retryInterval):
		}
	}
}

// seedRepositories stores externally supplied records that have no entry yet. Existing entries
// are never changed, so a person's edits stay.
func (s *service) seedRepositories(ctx context.Context, repositories []repository) error {
	for i := range repositories {
		repo := &repositories[i]
		_, err := s.loadRepository(ctx, repo.Name)
		if err == nil {
			continue
		}
		if !errors.Is(err, errNotFound) {
			return err
		}
		err = s.saveRepository(ctx, repo)
		if err != nil {
			return err
		}
		s.log.Info("added a seeded repository", "repository", repo.Name, "url", repo.URL)
	}
	return nil
}
