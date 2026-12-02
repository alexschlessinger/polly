package llm

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/messages"
)

const (
	maxHydratedArtifact = 64 << 20

	// Aggregate caps on the images one projected request may carry: the
	// portable request shape messages enforces on model-visible history.
	maxProjectedRequestImages     = messages.MaxPortableRequestImages
	maxProjectedEncodedImageBytes = messages.MaxEncodedImageHistoryBytes
)

var stableImageTokenPattern = regexp.MustCompile(`\[image (?:#[0-9]+|sha256:[0-9a-f]{64})\]`)

// ValidateImageProjection runs the deterministic image-selection phase of the
// provider projection over the given history without reading any artifact
// bytes. It reports the errors a subsequent Agent.Run would hit regardless of
// store state — unresolvable or ambiguous image references and the aggregate
// request caps — so callers can reject a prompt before durably persisting it.
func ValidateImageProjection(history []messages.ChatMessage) error {
	_, err := selectProjectedImages(messages.ModelVisible(history))
	return err
}

type imageSelection struct {
	latestUser int
	hasImages  bool
	selected   map[[2]int]bool
}

func selectProjectedImages(history []messages.ChatMessage) (imageSelection, error) {
	latestUser := lastIndex(history, isRealUser)
	hasAnyImages := false
	for i := range history {
		if len(history[i].Parts) == 0 {
			continue
		}
		for _, part := range history[i].Parts {
			if isImagePart(part) {
				hasAnyImages = true
				break
			}
		}
		if hasAnyImages {
			break
		}
	}
	if !hasAnyImages {
		if latestUser >= 0 {
			latestText := messageText(history[latestUser])
			if strings.Contains(latestText, "[image ") {
				if token := stableImageTokenPattern.FindString(latestText); token != "" {
					return imageSelection{}, fmt.Errorf("image reference %q is not available in this session", token)
				}
			}
		}
		return imageSelection{latestUser: latestUser}, nil
	}
	latestText := ""
	if latestUser >= 0 {
		latestText = messageText(history[latestUser])
	}
	lastAssistant := lastIndex(history, isAssistant)

	type candidate struct {
		message    int
		part       int
		name       string
		imageToken string
		reference  string
		id         string
		direct     bool
	}
	var candidates []candidate
	byName := make(map[string][]int)
	byReference := make(map[string][]int)
	byID := make(map[string][]int)
	directNames := make(map[string]bool)
	for i, msg := range history {
		for j, part := range msg.Parts {
			if !isImagePart(part) {
				continue
			}
			c := candidate{
				message:    i,
				part:       j,
				name:       part.FileName,
				imageToken: part.Reference,
				direct: i == latestUser ||
					(history[i].Role == messages.MessageRoleTool && i > latestUser && i > lastAssistant),
			}
			if part.Artifact != nil {
				c.name = part.Artifact.Name
				c.imageToken = part.Artifact.ImageToken
				c.reference = part.Artifact.Reference
				c.id = part.Artifact.ID
			}
			idx := len(candidates)
			candidates = append(candidates, c)
			if c.name != "" {
				byName[c.name] = append(byName[c.name], idx)
				if c.direct {
					directNames[c.name] = true
				}
			}
			addAlias := func(alias string) {
				if alias != "" {
					byReference[alias] = append(byReference[alias], idx)
				}
			}
			addAlias(c.imageToken)
			if c.reference != c.imageToken {
				addAlias(c.reference)
			}
			if part.Reference != c.imageToken && part.Reference != c.reference {
				addAlias(part.Reference)
			}
			if c.id != "" {
				byID[c.id] = append(byID[c.id], idx)
			}
		}
	}

	selectedCandidates := make(map[int]bool)
	for i, c := range candidates {
		if c.direct {
			selectedCandidates[i] = true
		}
	}
	identity := func(index int) string {
		c := candidates[index]
		if c.id != "" {
			return "id:" + c.id
		}
		return fmt.Sprintf("part:%d:%d", c.message, c.part)
	}
	disambiguatedNames := make(map[string]bool)
	selectUnique := func(indexes []int, label, ambiguityHint string, markDisambiguated bool) error {
		unique := make(map[string]int)
		for _, index := range indexes {
			// Keep the newest occurrence of identical immutable bytes.
			unique[identity(index)] = index
		}
		if len(unique) > 1 {
			return fmt.Errorf("%s %q matches multiple stored images; %s", label, ambiguityHint, "use its stable image token or artifact ID")
		}
		for _, index := range unique {
			selectedCandidates[index] = true
			if markDisambiguated && candidates[index].name != "" {
				disambiguatedNames[candidates[index].name] = true
			}
		}
		return nil
	}

	seenStableTokens := make(map[string]bool)
	for _, token := range stableImageTokenPattern.FindAllString(latestText, -1) {
		if seenStableTokens[token] {
			continue
		}
		seenStableTokens[token] = true
		indexes := byReference[token]
		if len(indexes) == 0 {
			return imageSelection{}, fmt.Errorf("image reference %q is not available in this session", token)
		}
		if err := selectUnique(indexes, "image reference", token, true); err != nil {
			return imageSelection{}, err
		}
	}
	for _, reference := range slices.Sorted(maps.Keys(byReference)) {
		if seenStableTokens[reference] || !strings.Contains(latestText, reference) {
			continue
		}
		if err := selectUnique(byReference[reference], "image reference", reference, true); err != nil {
			return imageSelection{}, err
		}
	}
	for _, id := range slices.Sorted(maps.Keys(byID)) {
		if !strings.Contains(latestText, id) {
			continue
		}
		if err := selectUnique(byID[id], "image artifact ID", id, true); err != nil {
			return imageSelection{}, err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		if directNames[name] || disambiguatedNames[name] || !containsFilenameMention(latestText, name) {
			continue
		}
		if err := selectUnique(byName[name], "image filename", name, false); err != nil {
			return imageSelection{}, err
		}
	}

	// The same immutable image can appear more than once (for example, when
	// read_artifact returns an image the current prompt already referenced).
	// Hydrate it only once, preferring the current user message, then a newly
	// returned tool image, then the newest historical occurrence.
	winners := make(map[string]int, len(selectedCandidates))
	for index := range candidates {
		if !selectedCandidates[index] {
			continue
		}
		key := identity(index)
		current, ok := winners[key]
		if !ok {
			winners[key] = index
			continue
		}
		candidatePriority := imageCandidatePriority(candidates[index].message, candidates[index].direct, latestUser)
		currentPriority := imageCandidatePriority(candidates[current].message, candidates[current].direct, latestUser)
		if candidatePriority > currentPriority ||
			(candidatePriority == currentPriority && candidates[index].message > candidates[current].message) {
			winners[key] = index
		}
	}
	selected := make(map[[2]int]bool, len(winners))
	totalImages := 0
	totalEncoded := 0
	for _, index := range winners {
		c := candidates[index]
		selected[[2]int{c.message, c.part}] = true
		totalImages++
		part := history[c.message].Parts[c.part]
		switch {
		case part.Artifact != nil:
			totalEncoded += base64.StdEncoding.EncodedLen(int(max(part.Artifact.Bytes, 0)))
		case part.ImageData != "":
			totalEncoded += len(part.ImageData)
		case strings.HasPrefix(part.ImageURL, "data:"):
			if comma := strings.IndexByte(part.ImageURL, ','); comma >= 0 {
				totalEncoded += len(part.ImageURL) - comma - 1
			}
		}
	}
	if totalImages > maxProjectedRequestImages {
		return imageSelection{}, fmt.Errorf("prompt selects %d images for the request; portable maximum is %d", totalImages, maxProjectedRequestImages)
	}
	if totalEncoded > maxProjectedEncodedImageBytes {
		return imageSelection{}, fmt.Errorf("selected images would send about %d encoded bytes; portable limit is %d MiB", totalEncoded, maxProjectedEncodedImageBytes>>20)
	}
	return imageSelection{latestUser: latestUser, hasImages: true, selected: selected}, nil
}

func projectImages(ctx context.Context, history []messages.ChatMessage, store artifacts.Store, cache *imageCache, owned bool) ([]messages.ChatMessage, int, bool, error) {
	if cache.omit {
		return history, 0, owned, nil
	}
	selection, err := selectProjectedImages(history)
	if err != nil {
		return nil, 0, owned, err
	}
	cache.retainSelectedImages(history, selection.selected)
	return projectSelectedImages(history, selection, owned, func(part messages.ContentPart) (messages.ContentPart, error) {
		return cache.hydrateImage(ctx, part, store)
	})
}

// projectSelectedImages applies selection and relocates images to the current
// exchange. hydrate supplies either provider bytes or an accounting placeholder;
// both paths retain exactly the same messages, parts and explanatory labels.
func projectSelectedImages(history []messages.ChatMessage, selection imageSelection, owned bool, hydrate func(messages.ContentPart) (messages.ContentPart, error)) ([]messages.ChatMessage, int, bool, error) {
	if !selection.hasImages {
		return history, 0, owned, nil
	}
	ensureOwned := func() {
		if !owned {
			history = slices.Clone(history)
			owned = true
		}
	}
	latestUser, selected := selection.latestUser, selection.selected
	var referenced []messages.ContentPart
	var currentToolImages []messages.ContentPart
	hydrated := 0
	for i := range history {
		if !slices.ContainsFunc(history[i].Parts, isImagePart) {
			continue
		}
		parts := make([]messages.ContentPart, 0, len(history[i].Parts))
		selectedCurrentImage := false
		for j, part := range history[i].Parts {
			if !isImagePart(part) {
				parts = append(parts, part)
				continue
			}
			if !selected[[2]int{i, j}] {
				continue
			}
			hydratedPart, err := hydrate(part)
			if err != nil {
				return nil, hydrated, owned, err
			}
			hydrated++
			switch {
			case i == latestUser:
				parts = append(parts, hydratedPart)
				selectedCurrentImage = true
			case history[i].Role == messages.MessageRoleTool && i > latestUser:
				currentToolImages = append(currentToolImages, hydratedPart)
			default:
				referenced = append(referenced, hydratedPart)
			}
		}
		ensureOwned()
		history[i].Parts = parts
		if i == latestUser && selectedCurrentImage {
			promoteMessageContentToTextPart(&history[i])
		}
	}

	if latestUser >= 0 && len(referenced) > 0 {
		ensureOwned()
		promoteMessageContentToTextPart(&history[latestUser])
		parts := history[latestUser].Parts
		history[latestUser].Parts = append(parts[:len(parts):len(parts)], referenced...)
	}
	if len(currentToolImages) > 0 {
		ensureOwned()
		parts := make([]messages.ContentPart, 0, len(currentToolImages)+1)
		parts = append(parts, messages.ContentPart{Type: "text", Text: "Images returned by the preceding tool call(s):"})
		parts = append(parts, currentToolImages...)
		history = append(history, syntheticUserMessage("", parts...))
	}
	return history, hydrated, owned, nil
}

// containsFilenameMention reports whether text mentions name as a standalone
// filename rather than as a substring of another filename (such as
// "new_chart.png" or "chart.png.bak"). '_', '-', and '.' stay in the identifier
// set on purpose (so Markdown "_chart.png_" is deliberately not matched); a
// trailing run of periods is treated as punctuation when followed by a
// non-identifier byte, and an ellipsis ("...") always ends the mention.
func containsFilenameMention(text, name string) bool {
	if name == "" {
		return false
	}
	isIdent := func(b byte) bool {
		return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == '-' || b == '.'
	}
	for offset := 0; offset < len(text); {
		idx := strings.Index(text[offset:], name)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(name)
		leftOK := start == 0 || !isIdent(text[start-1])
		k := end
		for k < len(text) && text[k] == '.' {
			k++
		}
		rightOK := k == len(text) || !isIdent(text[k]) || k-end >= 3
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
	return false
}

func messageText(msg messages.ChatMessage) string {
	if len(msg.Parts) == 0 {
		return msg.Content
	}
	var b strings.Builder
	if msg.Content != "" {
		b.WriteString(msg.Content)
	}
	for _, part := range msg.Parts {
		if part.Type != "text" || part.Text == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(part.Text)
	}
	return b.String()
}

func imageCandidatePriority(message int, direct bool, latestUser int) int {
	if message == latestUser {
		return 3
	}
	if direct {
		return 2
	}
	return 1
}

func isImagePart(part messages.ContentPart) bool {
	return part.Type == "image_base64" || part.Type == "image_url" || part.Type == "image_artifact" ||
		(part.Artifact != nil && part.Artifact.Kind == artifacts.KindImage)
}

// imageCache belongs to one Run: the encoded bytes of the stored images its
// requests hydrate, which are immutable, so every request after the first
// that selects an image sends it without reading the store again.
type imageCache struct {
	omit   bool // capability preparation already replaced media with text
	images map[string]cachedProjectionImage
	bytes  int
}

type cachedProjectionImage struct {
	bytes   int64
	encoded string
}

func (c *imageCache) retainSelectedImages(history []messages.ChatMessage, selected map[[2]int]bool) {
	if len(c.images) == 0 {
		return
	}
	ids := make(map[string]bool, len(selected))
	for index := range selected {
		if ref := history[index[0]].Parts[index[1]].Artifact; ref != nil {
			ids[ref.ID] = true
		}
	}
	for id, image := range c.images {
		if !ids[id] {
			delete(c.images, id)
			c.bytes -= len(image.encoded)
		}
	}
}

func (c *imageCache) hydrateImage(ctx context.Context, part messages.ContentPart, store artifacts.Store) (messages.ContentPart, error) {
	if part.Type == "image_base64" || part.Type == "image_url" {
		return part, nil
	}
	if part.Artifact == nil || part.Artifact.Kind != artifacts.KindImage {
		return messages.ContentPart{}, fmt.Errorf("invalid image artifact reference")
	}
	ref := part.Artifact
	if store == nil {
		return messages.ContentPart{}, fmt.Errorf("image artifact %s cannot be read without a store", ref.ID)
	}
	cached, ok := c.images[ref.ID]
	if ok && cached.bytes != ref.Bytes {
		return messages.ContentPart{}, fmt.Errorf("read image artifact %s: stored size does not match transcript reference", ref.ID)
	}
	if !ok {
		data, err := readArtifactBytes(ctx, store, ref.ID, ref.Bytes)
		if err != nil {
			return messages.ContentPart{}, fmt.Errorf("read image artifact %s: %w", ref.ID, err)
		}
		cached = cachedProjectionImage{bytes: ref.Bytes, encoded: base64.StdEncoding.EncodeToString(data)}
		// The selection pass releases unselected images first. This fallback
		// also bounds direct uses of hydrateImage outside that pass.
		if c.bytes+len(cached.encoded) > maxProjectedEncodedImageBytes {
			c.images, c.bytes = nil, 0
		}
		if len(cached.encoded) <= maxProjectedEncodedImageBytes {
			if c.images == nil {
				c.images = make(map[string]cachedProjectionImage)
			}
			c.images[ref.ID] = cached
			c.bytes += len(cached.encoded)
		}
	}
	return messages.ContentPart{Type: "image_base64", ImageData: cached.encoded, MimeType: ref.MIMEType, FileName: ref.Name}, nil
}

func validateArtifactSize(expected int64) error {
	if expected < 0 {
		return fmt.Errorf("invalid artifact size")
	}
	if expected > maxHydratedArtifact {
		return fmt.Errorf("artifact is too large to hydrate (%d bytes)", expected)
	}
	return nil
}

func readArtifactBytes(ctx context.Context, store artifacts.Store, id string, expected int64) ([]byte, error) {
	if err := validateArtifactSize(expected); err != nil {
		return nil, err
	}
	r, err := store.Open(ctx, id)
	if err != nil {
		return nil, err
	}
	data, readErr := readArtifactData(r, expected)
	closeErr := r.Close()
	if readErr != nil || closeErr != nil {
		return nil, errors.Join(readErr, closeErr)
	}
	return data, nil
}

func readArtifactData(r io.Reader, expected int64) ([]byte, error) {
	if err := validateArtifactSize(expected); err != nil {
		return nil, err
	}
	data := make([]byte, expected)
	if _, err := io.ReadFull(r, data); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, fmt.Errorf("stored size does not match transcript reference")
		}
		return nil, err
	}
	var extra [1]byte
	n, err := r.Read(extra[:])
	if n > 0 {
		return nil, fmt.Errorf("stored size does not match transcript reference")
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return data, nil
}
