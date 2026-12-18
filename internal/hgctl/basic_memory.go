package hgctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/x2x3studio/hgctl/internal/fsx"
	"github.com/x2x3studio/hgctl/internal/proc"

	"github.com/x2x3studio/hgctl/internal/config"
)

func (a *App) setupBasicMemory(ctx context.Context) error {
	if !proc.Exists("basic-memory") {
		return errors.New("basic-memory is not installed")
	}
	state, err := config.LoadState(a.Paths)
	if err != nil {
		return err
	}
	project, created, err := a.ensureBasicMemoryProject(ctx, &state)
	if err != nil {
		return fmt.Errorf("Basic Memory project: %w", err)
	}
	ownership := basicMemoryOwnershipForSetup(state.BasicMemoryProject, project, created, a.Paths.Vault)
	state.BasicMemoryProject = &ownership
	if err := config.SaveState(a.Paths, state); err != nil {
		return err
	}
	if err := a.reindexBasicMemory(ctx); err != nil {
		return fmt.Errorf("Basic Memory reindex: %w", err)
	}
	return nil
}

// basicMemoryReadOnlyEnv intentionally sets no crippling flags. Permalinks,
// semantic search, and hybrid retrieval stay at Basic Memory's defaults so the
// wikilink graph and semantic recall work. The vault is a disposable copy that
// is decoupled from the git worktree, so permalink frontmatter writes there are
// harmless and never dirty tracked history.
var basicMemoryReadOnlyEnv []string

// repairBasicMemoryPermalinks removes the legacy global switch older Hourglass
// installs set. Without permalinks Basic Memory indexes entities but project-scoped
// recall and the wikilink graph return zero results. The bool reports that the
// incremental file manifest is now stale and the caller must force one full scan.
func (a *App) repairBasicMemoryPermalinks() (bool, error) {
	path := filepath.Join(a.Paths.Home, ".basic-memory", "config.json")
	content, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var settings map[string]any
	if err := json.Unmarshal(content, &settings); err != nil {
		return false, fmt.Errorf("parse Basic Memory config: %w", err)
	}
	disabled, _ := settings["disable_permalinks"].(bool)
	if !disabled {
		return false, nil
	}
	settings["disable_permalinks"] = false
	return true, fsx.WriteJSON(path, settings, 0o600)
}

const (
	defaultBilingualEmbeddingModel = "jinaai/jina-embeddings-v2-base-zh"
	defaultBilingualEmbeddingDims  = 768
	defaultBilingualMinSimilarity  = 0.45
	defaultBilingualBatchSize      = 32
)

type basicMemoryEmbeddingConfig struct {
	Enabled    bool
	Model      string
	Dimensions int
}

func (a *App) readBasicMemoryEmbeddingConfig() (basicMemoryEmbeddingConfig, error) {
	path := filepath.Join(a.Paths.Home, ".basic-memory", "config.json")
	content, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return basicMemoryEmbeddingConfig{}, nil
	}
	if err != nil {
		return basicMemoryEmbeddingConfig{}, err
	}
	var settings map[string]any
	if err := json.Unmarshal(content, &settings); err != nil {
		return basicMemoryEmbeddingConfig{}, fmt.Errorf("parse Basic Memory config: %w", err)
	}
	if enabled, ok := settings["semantic_search_enabled"].(bool); ok && !enabled {
		return basicMemoryEmbeddingConfig{Enabled: false}, nil
	}
	model, _ := settings["semantic_embedding_model"].(string)
	if model == "" {
		return basicMemoryEmbeddingConfig{Enabled: false}, nil
	}
	dims := 0
	if rawDims, ok := settings["semantic_embedding_dimensions"].(float64); ok && rawDims > 0 {
		dims = int(rawDims)
	}
	return basicMemoryEmbeddingConfig{
		Enabled:    true,
		Model:      model,
		Dimensions: dims,
	}, nil
}

func basicMemoryHasVectorEntries(ctx context.Context) (bool, error) {
	out, err := proc.RunEnv(ctx, "", basicMemoryReadOnlyEnv, "basic-memory", "tool", "search-notes",
		"knowledge", "--vector", "--project", config.ProjectName, "--page-size", "1", "--json")
	if err != nil {
		return false, err
	}
	var payload struct {
		Results []json.RawMessage `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		return false, fmt.Errorf("parse vector probe response: %w", err)
	}
	return len(payload.Results) > 0, nil
}

// repairBasicMemoryRecallConfig upgrades Basic Memory's English-only default
// embedding model and hybrid search default for bilingual Chinese/English
// recall, without overwriting custom models chosen by the operator.
// Returns (configChanged, reembedNeeded, err).
func (a *App) repairBasicMemoryRecallConfig() (bool, bool, error) {
	path := filepath.Join(a.Paths.Home, ".basic-memory", "config.json")
	content, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	var settings map[string]any
	if err := json.Unmarshal(content, &settings); err != nil {
		return false, false, fmt.Errorf("parse Basic Memory config: %w", err)
	}
	changed := false
	reembed := false

	model, _ := settings["semantic_embedding_model"].(string)
	if model == "" || model == "bge-small-en-v1.5" || model == "BAAI/bge-small-en-v1.5" {
		settings["semantic_embedding_model"] = defaultBilingualEmbeddingModel
		settings["semantic_embedding_dimensions"] = defaultBilingualEmbeddingDims
		settings["semantic_min_similarity"] = defaultBilingualMinSimilarity
		if batch, ok := settings["semantic_embedding_batch_size"].(float64); !ok || batch <= 4 {
			settings["semantic_embedding_batch_size"] = defaultBilingualBatchSize
		}
		changed = true
		reembed = true
	} else if model == defaultBilingualEmbeddingModel {
		if dims, ok := settings["semantic_embedding_dimensions"].(float64); !ok || int(dims) != defaultBilingualEmbeddingDims {
			settings["semantic_embedding_dimensions"] = defaultBilingualEmbeddingDims
			changed = true
			reembed = true
		}
	}

	if searchType, _ := settings["default_search_type"].(string); searchType == "" {
		settings["default_search_type"] = "vector"
		changed = true
	}

	if !changed {
		return false, false, nil
	}
	return true, reembed, fsx.WriteJSON(path, settings, 0o600)
}

func (a *App) reindexBasicMemory(ctx context.Context) error {
	forceFull, err := a.repairBasicMemoryPermalinks()
	if err != nil {
		return err
	}
	_, reembed, err := a.repairBasicMemoryRecallConfig()
	if err != nil {
		return err
	}
	embCfg, err := a.readBasicMemoryEmbeddingConfig()
	if err != nil {
		return err
	}
	head, err := proc.Run(ctx, a.Paths.Shared, "git", "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	head = strings.TrimSpace(head)
	state, err := config.LoadState(a.Paths)
	if err != nil {
		return err
	}
	if state.BasicMemoryProject == nil || state.BasicMemoryProject.ExternalID == "" || state.BasicMemoryProject.Path == "" ||
		fsx.Canonical(state.BasicMemoryProject.Path) != fsx.Canonical(a.Paths.Vault) {
		return errors.New("Basic Memory project identity is not configured")
	}
	projectID := state.BasicMemoryProject.ExternalID
	indexed, indexedErr := config.LoadIndexReceipt(a.Paths)
	if errors.Is(indexedErr, fsx.ErrUnsupportedSchema) {
		return indexedErr
	}

	saveReceipt := func(pid string) error {
		receipt := config.IndexReceipt{
			SharedSHA:         head,
			ProjectExternalID: pid,
		}
		if embCfg.Enabled {
			receipt.EmbeddingModel = embCfg.Model
			receipt.EmbeddingDimensions = embCfg.Dimensions
		}
		return config.SaveIndexReceipt(a.Paths, receipt)
	}

	baseCurrent := !forceFull && indexedErr == nil &&
		indexed.SharedSHA == head && indexed.ProjectExternalID == projectID
	productUnchanged := !forceFull && !baseCurrent && indexedErr == nil &&
		indexed.ProjectExternalID == projectID &&
		productUnchangedBetween(ctx, a.Paths.Shared, indexed.SharedSHA, head)

	embMismatch := embCfg.Enabled && (reembed || indexedErr != nil ||
		indexed.EmbeddingModel != embCfg.Model ||
		indexed.EmbeddingDimensions != embCfg.Dimensions)

	reembedOnly := false
	if baseCurrent || productUnchanged {
		if !embMismatch {
			if baseCurrent {
				return nil
			}
			// shared moved but the PRODUCT did not; re-point the receipt and skip
			// loading the local embedding model (~45s CPU for a no-op).
			return saveReceipt(projectID)
		}
		// Embedding config differs from what was recorded in the receipt. If the
		// vault has no notes yet, or if a legacy receipt lacked embedding fields
		// while vectors are already present in the DB, stamp the receipt without
		// forcing a redundant multi-minute re-embed.
		if productNoteCount(a.Paths.Vault) == 0 {
			return saveReceipt(projectID)
		}
		if !reembed && indexedErr == nil && indexed.EmbeddingModel == "" && proc.Exists("basic-memory") {
			if hasVec, probeErr := basicMemoryHasVectorEntries(ctx); probeErr == nil && hasVec {
				return saveReceipt(projectID)
			}
		}
		reembedOnly = true
	}

	if !proc.Exists("basic-memory") {
		return errors.New("basic-memory is not installed")
	}
	project, err := a.resolveBasicMemoryProject(ctx)
	if err != nil {
		return err
	}
	projectID = project.ExternalID
	if _, err := a.repairBasicMemoryVectorCleanup(ctx); err != nil {
		return fmt.Errorf("Basic Memory compatibility: %w", err)
	}
	args := []string{"reindex", "--project", config.ProjectName}
	if reembedOnly {
		args = append(args, "--full", "--embeddings")
	} else if forceFull || embMismatch {
		args = append(args, "--full")
	}
	if _, err := proc.RunEnv(ctx, "", basicMemoryReadOnlyEnv, "basic-memory", args...); err != nil {
		return err
	}
	return saveReceipt(projectID)
}

// basicMemoryIndexedCount asks the index how many entries it actually holds.
//
// The receipt proves a reindex once ran to completion for a given shared sha; it
// proves nothing about whether that result is still there. A dropped or reset
// database leaves the receipt untouched, so `doctor` reported a current index
// while recall returned nothing - the exact shape of failure this codebase calls
// worse than no check at all, only inverted.
//
// The permalink wildcard is the one filter that matches the whole corpus without
// depending on any single note's text. A title probe would ride on FTS escaping
// of a title chosen at random from the vault, so a note with a quote or an
// operator in it would fail the probe and make doctor report a healthy index as
// broken.
func basicMemoryIndexedCount(ctx context.Context) (int, error) {
	out, err := proc.RunEnv(ctx, "", basicMemoryReadOnlyEnv, "basic-memory", "tool", "search-notes",
		"--permalink", "*", "--project", config.ProjectName)
	if err != nil {
		return 0, err
	}
	var payload struct {
		Total *int `json:"total"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		return 0, fmt.Errorf("parse index probe response: %w", err)
	}
	if payload.Total == nil {
		return 0, errors.New("index probe response carried no total")
	}
	return *payload.Total, nil
}

type basicMemoryProject struct {
	Name       string `json:"name"`
	ExternalID string `json:"external_id"`
	LocalPath  string `json:"local_path"`
	Path       string `json:"path"`
}

func (p basicMemoryProject) CanonicalPath() string {
	path := p.LocalPath
	if path == "" {
		path = p.Path
	}
	return fsx.Canonical(path)
}

func listBasicMemoryProjects(ctx context.Context) ([]basicMemoryProject, error) {
	out, err := proc.RunEnv(ctx, "", basicMemoryReadOnlyEnv, "basic-memory", "tool", "list-projects", "--local")
	if err != nil {
		return nil, err
	}
	var listing struct {
		Projects []basicMemoryProject `json:"projects"`
	}
	if err := json.Unmarshal([]byte(out), &listing); err != nil {
		return nil, err
	}
	return listing.Projects, nil
}

func (a *App) resolveBasicMemoryProject(ctx context.Context) (basicMemoryProject, error) {
	if !proc.Exists("basic-memory") {
		return basicMemoryProject{}, errors.New("basic-memory is not installed")
	}
	state, err := config.LoadState(a.Paths)
	if err != nil {
		return basicMemoryProject{}, fmt.Errorf("load Basic Memory identity: %w", err)
	}
	if state.BasicMemoryProject == nil || state.BasicMemoryProject.ExternalID == "" ||
		fsx.Canonical(state.BasicMemoryProject.Path) != fsx.Canonical(a.Paths.Vault) {
		return basicMemoryProject{}, errors.New("Basic Memory project identity is not configured for the shared vault")
	}
	projects, err := listBasicMemoryProjects(ctx)
	if err != nil {
		return basicMemoryProject{}, fmt.Errorf("list Basic Memory projects: %w", err)
	}
	var named []basicMemoryProject
	for _, project := range projects {
		if project.Name == config.ProjectName {
			named = append(named, project)
		}
	}
	if len(named) != 1 {
		return basicMemoryProject{}, fmt.Errorf("Basic Memory project %q resolved %d times", config.ProjectName, len(named))
	}
	project := named[0]
	if (project.LocalPath == "" && project.Path == "") || project.ExternalID != state.BasicMemoryProject.ExternalID ||
		project.CanonicalPath() != fsx.Canonical(a.Paths.Vault) {
		return basicMemoryProject{}, errors.New("Basic Memory project identity or shared path changed")
	}
	return project, nil
}

func (a *App) verifyBasicMemoryIndexReceipt(ctx context.Context, project basicMemoryProject) (string, error) {
	head, err := proc.Run(ctx, a.Paths.Shared, "git", "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("read shared revision: %w", err)
	}
	head = strings.TrimSpace(head)
	receipt, err := config.LoadIndexReceipt(a.Paths)
	if err != nil {
		return "", fmt.Errorf("load Basic Memory index receipt: %w", err)
	}
	if receipt.SharedSHA != head || receipt.ProjectExternalID != project.ExternalID {
		return "", errors.New("Basic Memory index is not current for the shared revision")
	}
	return head, nil
}

func (a *App) ensureBasicMemoryProject(ctx context.Context, state *config.State) (basicMemoryProject, bool, error) {
	projects, err := listBasicMemoryProjects(ctx)
	if err != nil {
		return basicMemoryProject{}, false, err
	}
	want := fsx.Canonical(a.Paths.Vault)
	for _, project := range projects {
		if project.Name != config.ProjectName {
			continue
		}
		if project.CanonicalPath() != want {
			return basicMemoryProject{}, false, fmt.Errorf("project %q already points to %s", config.ProjectName, project.CanonicalPath())
		}
		if project.ExternalID == "" {
			return basicMemoryProject{}, false, fmt.Errorf("project %q has no external identity", config.ProjectName)
		}
		return project, false, nil
	}
	previous := state.BasicMemoryProject
	state.BasicMemoryProject = &config.BasicMemoryOwnership{
		Path: fsx.Canonical(a.Paths.Vault), Managed: true, Pending: true,
	}
	if err := config.SaveState(a.Paths, *state); err != nil {
		state.BasicMemoryProject = previous
		return basicMemoryProject{}, false, fmt.Errorf("record Basic Memory create intent: %w", err)
	}
	_, err = proc.RunEnv(ctx, "", basicMemoryReadOnlyEnv, "basic-memory", "project", "add", config.ProjectName, a.Paths.Vault, "--local")
	if err != nil {
		return basicMemoryProject{}, false, err
	}
	projects, err = listBasicMemoryProjects(ctx)
	if err != nil {
		return basicMemoryProject{}, false, err
	}
	for _, project := range projects {
		if project.Name == config.ProjectName && project.ExternalID != "" && project.CanonicalPath() == want {
			return project, true, nil
		}
	}
	return basicMemoryProject{}, false, errors.New("Basic Memory did not return the created project identity")
}

func basicMemoryOwnershipForSetup(previous *config.BasicMemoryOwnership, project basicMemoryProject, created bool, vault string) config.BasicMemoryOwnership {
	managed := created
	if !created && previous != nil && previous.Managed {
		managed = basicMemoryOwnershipMatches(*previous, []basicMemoryProject{project}, vault) ||
			(previous.Pending && fsx.Canonical(previous.Path) == fsx.Canonical(vault))
	}
	return config.BasicMemoryOwnership{
		ExternalID: project.ExternalID,
		Path:       project.CanonicalPath(),
		Managed:    managed,
		Pending:    false,
	}
}

func (a *App) removeManagedBasicMemoryProject(ctx context.Context) error {
	state, err := config.LoadState(a.Paths)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load state: %w", err)
	}
	if !proc.Exists("basic-memory") || state.BasicMemoryProject == nil || !state.BasicMemoryProject.Managed {
		return nil
	}
	projects, err := listBasicMemoryProjects(ctx)
	if err != nil {
		return fmt.Errorf("Basic Memory project check: %w", err)
	}
	owned := basicMemoryOwnershipMatches(*state.BasicMemoryProject, projects, a.Paths.Vault)
	if !owned && state.BasicMemoryProject.Pending && fsx.Canonical(state.BasicMemoryProject.Path) == fsx.Canonical(a.Paths.Vault) {
		matches := 0
		for _, project := range projects {
			if project.Name == config.ProjectName && project.ExternalID != "" && project.CanonicalPath() == fsx.Canonical(a.Paths.Vault) {
				matches++
			}
		}
		owned = matches == 1
	}
	if !owned {
		return nil
	}
	if _, err := proc.RunEnv(ctx, "", basicMemoryReadOnlyEnv, "basic-memory", "project", "remove", config.ProjectName, "--local"); err != nil {
		return fmt.Errorf("Basic Memory project remove: %w", err)
	}
	state.BasicMemoryProject = nil
	if err := config.SaveState(a.Paths, state); err != nil {
		return fmt.Errorf("clear Basic Memory ownership: %w", err)
	}
	if err := os.Remove(a.Paths.IndexedSHA); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove Basic Memory index receipt: %w", err)
	}
	return nil
}

func basicMemoryOwnershipMatches(ownership config.BasicMemoryOwnership, projects []basicMemoryProject, expectedPath string) bool {
	want := fsx.Canonical(expectedPath)
	if ownership.ExternalID == "" || fsx.Canonical(ownership.Path) != want {
		return false
	}
	for _, project := range projects {
		if project.Name == config.ProjectName && project.ExternalID == ownership.ExternalID && project.CanonicalPath() == want {
			return true
		}
	}
	return false
}
