package ecr

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/registry"
)

type lifecyclePolicy struct {
	Rules []lifecycleRule `json:"rules"`
}

type lifecycleRule struct {
	Priority  int                `json:"rulePriority"`
	Selection lifecycleSelection `json:"selection"`
	Action    lifecycleAction    `json:"action"`
}

type lifecycleSelection struct {
	TagStatus string   `json:"tagStatus"`
	Prefixes  []string `json:"tagPrefixList"`
	Patterns  []string `json:"tagPatternList"`
	CountType string   `json:"countType"`
	CountUnit string   `json:"countUnit"`
	Count     int      `json:"countNumber"`
}

type lifecycleAction struct {
	Type string `json:"type"`
}

type lifecycleImage struct {
	Digest   string
	Tags     []string
	Pushed   time.Time
	Children []string
}

type previewResult struct {
	Digest   string          `json:"imageDigest"`
	Tags     []string        `json:"imageTags"`
	Pushed   protocol.Time   `json:"imagePushedAt"`
	Priority int             `json:"appliedRulePriority"`
	Action   lifecycleAction `json:"action"`
}

type lifecycleInput struct {
	repositoryInput
	Text string `json:"lifecyclePolicyText"`
	pageInput
	IDs    []imageID   `json:"imageIds"`
	Filter imageFilter `json:"filter"`
}

type lifecycleOutput struct {
	repositoryInput
	Text          string         `json:"lifecyclePolicyText"`
	LastEvaluated *protocol.Time `json:"lastEvaluatedAt,omitempty"`
}

type lifecycleRecord struct {
	Text      string
	Next      time.Time
	Evaluated *protocol.Time
}

type previewOutput struct {
	repositoryInput
	Text    string          `json:"lifecyclePolicyText"`
	Status  string          `json:"status"`
	Results []previewResult `json:"previewResults,omitempty"`
	Summary *previewSummary `json:"summary,omitempty"`
	Next    string          `json:"nextToken,omitempty"`
}

type previewSummary struct {
	Expiring int `json:"expiringImageTotalCount"`
}

func (s *Service) registerLifecycle() {
	register(s, "PutLifecyclePolicy", s.putLifecycle)
	register(s, "GetLifecyclePolicy", s.getLifecycle)
	register(s, "DeleteLifecyclePolicy", s.deleteLifecycle)
	register(s, "StartLifecyclePolicyPreview", s.startPreview)
	register(s, "GetLifecyclePolicyPreview", s.getPreview)
}

func decodePolicy(text string) (lifecyclePolicy, error) {
	var policy lifecyclePolicy
	if err := json.Unmarshal([]byte(text), &policy); err != nil || len(policy.Rules) == 0 {
		return policy, invalid("Invalid lifecycle policy: specify a JSON object containing rules.")
	}
	priorities := map[int]bool{}
	untagged := false
	highest := 0
	anyPriority := 0
	for _, rule := range policy.Rules {
		sel := rule.Selection
		if rule.Priority < 1 || priorities[rule.Priority] || rule.Action.Type != "expire" || sel.Count < 1 {
			return policy, invalid("Invalid lifecycle policy rule.")
		}
		priorities[rule.Priority] = true
		highest = max(highest, rule.Priority)
		switch sel.TagStatus {
		case "tagged":
			if (len(sel.Prefixes) == 0) == (len(sel.Patterns) == 0) {
				return policy, invalid("A tagged lifecycle rule requires either tagPrefixList or tagPatternList.")
			}
			for _, value := range slices.Concat(sel.Prefixes, sel.Patterns) {
				if value == "" || strings.Count(value, "*") > 4 {
					return policy, invalid("Invalid lifecycle rule tag filter.")
				}
			}
		case "any", "untagged":
			if len(sel.Prefixes)+len(sel.Patterns) > 0 {
				return policy, invalid("Only tagged rules may specify tag filters.")
			}
			if sel.TagStatus == "any" {
				if anyPriority != 0 {
					return policy, invalid("Only one lifecycle rule may select any tag status.")
				}
				anyPriority = rule.Priority
			} else {
				if untagged {
					return policy, invalid("Only one lifecycle rule may select untagged images.")
				}
				untagged = true
			}
		default:
			return policy, invalid("Invalid lifecycle rule tagStatus.")
		}
		if !((sel.CountType == "imageCountMoreThan" && sel.CountUnit == "") ||
			(sel.CountType == "sinceImagePushed" && sel.CountUnit == "days")) {
			return policy, invalid("Invalid lifecycle rule countType or countUnit.")
		}
	}
	if anyPriority != 0 && anyPriority != highest {
		return policy, invalid("The lifecycle rule with tagStatus any must have the highest rulePriority.")
	}
	return policy, nil
}

func selectImage(selection lifecycleSelection, image lifecycleImage) bool {
	if !matchesTagStatus(strings.ToUpper(selection.TagStatus), image.Tags) {
		return false
	}
	for _, prefix := range selection.Prefixes {
		if !slices.ContainsFunc(image.Tags, func(tag string) bool { return strings.HasPrefix(tag, prefix) }) {
			return false
		}
	}
	for _, pattern := range selection.Patterns {
		if !slices.ContainsFunc(image.Tags, func(tag string) bool { return wildcardMatch(pattern, tag) }) {
			return false
		}
	}
	return true
}

// evaluateLifecycle matches every rule against the original image set, then
// applies the results in priority order.
func evaluateLifecycle(policy lifecyclePolicy, images []lifecycleImage, now time.Time) []previewResult {
	rules := slices.Clone(policy.Rules)
	slices.SortFunc(rules, func(a, b lifecycleRule) int { return a.Priority - b.Priority })
	ordered := slices.Clone(images)
	slices.SortFunc(ordered, func(a, b lifecycleImage) int {
		if order := b.Pushed.Compare(a.Pushed); order != 0 {
			return order
		}
		return strings.Compare(a.Digest, b.Digest)
	})
	claimed := map[string]bool{}
	selected := map[string]bool{}
	results := []previewResult{}
	for _, rule := range rules {
		sel := rule.Selection
		count := 0
		for _, image := range ordered {
			if !selectImage(sel, image) {
				continue
			}
			count++
			expire := count > sel.Count
			if sel.CountType == "sinceImagePushed" {
				expire = now.Sub(image.Pushed).Hours()/24 > float64(sel.Count)
			}
			if !claimed[image.Digest] && expire {
				selected[image.Digest] = true
				results = append(results, previewResult{image.Digest, image.Tags, protocol.At(image.Pushed), rule.Priority, rule.Action})
			}
			claimed[image.Digest] = true
		}
	}
	// A child can expire only if all the indexes that name it also expire.
	for changed := true; changed; {
		changed = false
		for _, image := range images {
			if selected[image.Digest] {
				continue
			}
			for _, child := range image.Children {
				if selected[child] {
					delete(selected, child)
					changed = true
				}
			}
		}
	}
	return slices.DeleteFunc(results, func(result previewResult) bool { return !selected[result.Digest] })
}

func readLifecycle(db *sql.DB, ref repoRef) (lifecycleRecord, error) {
	var record lifecycleRecord
	err := load(db, ref.region, "lifecycle", ref.name, &record)
	if errors.Is(err, sql.ErrNoRows) {
		err = bad("LifecyclePolicyNotFoundException", "The lifecycle policy does not exist within the repository with name '%s' in the registry with id '%s'", ref.name, ref.account)
	}
	return record, err
}

func (s *Service) putLifecycle(ctx context.Context, in *lifecycleInput) (*lifecycleOutput, error) {
	db, ref, _, err := s.findRepository(ctx, in.repositoryInput)
	if err != nil {
		return nil, err
	}
	if _, err := decodePolicy(in.Text); err != nil {
		return nil, err
	}
	record := lifecycleRecord{Text: in.Text, Next: s.now().Add(24 * time.Hour)}
	return &lifecycleOutput{inFor(ref), record.Text, nil}, save(db, ref.region, "lifecycle", ref.name, record)
}

func (s *Service) getLifecycle(ctx context.Context, in *repositoryInput) (*lifecycleOutput, error) {
	db, ref, _, err := s.findRepository(ctx, *in)
	if err != nil {
		return nil, err
	}
	record, err := readLifecycle(db, ref)
	return &lifecycleOutput{inFor(ref), record.Text, record.Evaluated}, err
}

func (s *Service) deleteLifecycle(ctx context.Context, in *repositoryInput) (*lifecycleOutput, error) {
	db, ref, _, err := s.findRepository(ctx, *in)
	if err != nil {
		return nil, err
	}
	record, err := readLifecycle(db, ref)
	if err != nil {
		return nil, err
	}
	return &lifecycleOutput{inFor(ref), record.Text, record.Evaluated}, remove(db, ref.region, "lifecycle", ref.name)
}

func lifecycleImages(db *sql.DB, ref repoRef) ([]lifecycleImage, error) {
	digests, err := imageDigests(db, ref)
	if err != nil {
		return nil, err
	}
	repo := ref.registryRepo()
	var images []lifecycleImage
	for _, digest := range digests {
		stored, err := registry.GetManifest(db, repo, digest)
		if err != nil {
			return nil, err
		}
		tags, err := registry.Tags(db, repo, digest)
		if err != nil {
			return nil, err
		}
		image := lifecycleImage{Digest: digest, Tags: tags, Pushed: stored.Created}
		if registry.IsIndex(stored.MediaType) {
			manifest, _, err := registry.ParseManifest(stored.Content, stored.MediaType)
			if err != nil {
				return nil, err
			}
			for _, child := range manifest.Manifests {
				image.Children = append(image.Children, child.Digest)
			}
		}
		images = append(images, image)
	}
	return images, nil
}

func (s *Service) startPreview(ctx context.Context, in *lifecycleInput) (*previewOutput, error) {
	db, ref, _, err := s.findRepository(ctx, in.repositoryInput)
	if err != nil {
		return nil, err
	}
	text := in.Text
	if text == "" {
		record, err := readLifecycle(db, ref)
		if err != nil {
			return nil, err
		}
		text = record.Text
	}
	policy, err := decodePolicy(text)
	if err != nil {
		return nil, err
	}
	images, err := lifecycleImages(db, ref)
	if err != nil {
		return nil, err
	}
	results := evaluateLifecycle(policy, images, s.now())
	out := &previewOutput{repositoryInput: inFor(ref), Text: text, Status: "COMPLETE", Results: results, Summary: &previewSummary{len(results)}}
	if err := save(db, ref.region, "preview", ref.name, out); err != nil {
		return nil, err
	}
	return &previewOutput{repositoryInput: inFor(ref), Text: text, Status: out.Status}, nil
}

func (s *Service) getPreview(ctx context.Context, in *lifecycleInput) (*previewOutput, error) {
	db, ref, _, err := s.findRepository(ctx, in.repositoryInput)
	if err != nil {
		return nil, err
	}
	var out previewOutput
	err = load(db, ref.region, "preview", ref.name, &out)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, bad("LifecyclePolicyPreviewNotFoundException", "No lifecycle policy preview exists for repository '%s'.", ref.name)
	}
	if err != nil {
		return nil, err
	}
	if !validTagStatus(in.Filter.TagStatus) {
		return nil, invalid("Invalid tagStatus.")
	}
	results := slices.DeleteFunc(out.Results, func(result previewResult) bool {
		return !matchesTagStatus(in.Filter.TagStatus, result.Tags) || len(in.IDs) != 0 && !slices.ContainsFunc(in.IDs, func(id imageID) bool {
			return (id.Digest != "" || id.Tag != "") && (id.Digest == "" || result.Digest == id.Digest) &&
				(id.Tag == "" || slices.Contains(result.Tags, id.Tag))
		})
	})
	out.Results, out.Next, err = paginate(results, in.pageInput, 100, 1000)
	return &out, err
}

// Tick expires images in accounts with lifecycle policies, on the service clock.
func (s *Service) Tick(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	accounts, err := awslocal.ListAccounts(s.dir)
	if err != nil {
		return
	}
	for _, account := range accounts {
		if ctx.Err() != nil {
			return
		}
		db, err := s.db(account)
		if err != nil {
			continue
		}
		if err := s.runPolicies(db, account, s.now()); err != nil {
			log.Printf("ecr: evaluate lifecycle policies for %s: %v", account, err)
		}
		if err := s.replicate(ctx, db, account); err != nil {
			log.Printf("ecr: replicate images of %s: %v", account, err)
		}
	}
}

func (s *Service) runPolicies(db *sql.DB, account string, now time.Time) error {
	rows, err := db.Query(`SELECT region,name FROM ecr_objects WHERE kind='lifecycle'`)
	if err != nil {
		return err
	}
	var refs []repoRef
	for rows.Next() {
		ref := repoRef{account: account}
		if err := rows.Scan(&ref.region, &ref.name); err != nil {
			rows.Close()
			return err
		}
		refs = append(refs, ref)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, ref := range refs {
		if err := expireImages(db, ref, now); err != nil {
			return err
		}
	}
	return nil
}

func expireImages(db *sql.DB, ref repoRef, now time.Time) error {
	record, err := readLifecycle(db, ref)
	if err != nil || now.Before(record.Next) {
		return err
	}
	policy, err := decodePolicy(record.Text)
	if err != nil {
		return err
	}
	images, err := lifecycleImages(db, ref)
	if err != nil {
		return err
	}
	results := evaluateLifecycle(policy, images, now)
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, result := range results {
		if err := deleteManifestRows(tx, ref.registryRepo(), result.Digest); err != nil {
			return err
		}
	}
	record.Next = now.Add(24 * time.Hour)
	record.Evaluated = protocol.TimePtr(now)
	if err := save(tx, ref.region, "lifecycle", ref.name, record); err != nil {
		return err
	}
	return tx.Commit()
}
