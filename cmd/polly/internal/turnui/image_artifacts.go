package turnui

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/markdown"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/sandboxprofile"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/images"
	"github.com/alexschlessinger/pollytool/messages"
)

const MaxLocalImageBytes = images.MaxSourceBytes

// ReadImageArtifact returns the stored bytes of an image artifact, refusing a
// missing store, invalid metadata, and a blob whose size no longer matches
// ref. Every projection of a stored image back into the inline form reads
// through here.
func ReadImageArtifact(ctx context.Context, store artifacts.Store, ref *artifacts.Ref) ([]byte, error) {
	if store == nil {
		return nil, fmt.Errorf("no session store")
	}
	if ref == nil || ref.Kind != artifacts.KindImage || !artifacts.ValidID(ref.ID) || ref.Bytes < 0 || ref.Bytes > int64(MaxLocalImageBytes) {
		return nil, fmt.Errorf("invalid artifact metadata")
	}
	r, err := store.Open(ctx, ref.ID)
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(r, ref.Bytes+1))
	if err := errors.Join(readErr, r.Close()); err != nil {
		return nil, err
	}
	if int64(len(data)) != ref.Bytes {
		return nil, fmt.Errorf("stored size changed")
	}
	return data, nil
}

// ArtifactImagePart projects a stored image artifact back into the inline
// image_base64 form under the given user-visible reference.
func ArtifactImagePart(ref *artifacts.Ref, data []byte, reference string) messages.ContentPart {
	return messages.ContentPart{
		Type: "image_base64", ImageData: base64.StdEncoding.EncodeToString(data),
		MimeType: ref.MIMEType, FileName: ref.Name, Reference: reference,
	}
}

// StoreImagePart puts an inline image_base64 part into the artifact store.
// reference becomes the blob's ImageToken and Reference; "" leaves both unset.
func StoreImagePart(ctx context.Context, store artifacts.Store, part messages.ContentPart, reference string) (artifacts.Ref, error) {
	data, err := base64.StdEncoding.DecodeString(part.ImageData)
	if err != nil || len(data) == 0 {
		return artifacts.Ref{}, fmt.Errorf("invalid or empty base64 data")
	}
	return store.Put(ctx, artifacts.Blob{
		Kind: artifacts.KindImage, MIMEType: part.MimeType, Name: part.FileName,
		ImageToken: reference, Reference: reference, Data: data,
	})
}

// AttachmentCacheDir holds clipboard captures and exact-byte prepared-message
// previews. Files must outlive the turn that created them (scrollback
// thumbnails read them on every draw) but not the machine; stale cache entries
// are swept on REPL start.
func AttachmentCacheDir() (string, error) {
	dir, err := AttachmentCachePath()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// AttachmentCachePath names the attachment cache without creating it.
func AttachmentCachePath() (string, error) {
	base, err := sandboxprofile.PollyCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "attachments"), nil
}

const attachmentCacheMaxAge = 14 * 24 * time.Hour

// Tool calls may finish in parallel and materialize the same digest at once.
// Serialize cache writes so a renderer never observes a partially rewritten
// image from another result in this process.
var preparedImageCacheMu sync.Mutex

func SweepAttachmentCache(dir string, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if now.Sub(info.ModTime()) > attachmentCacheMaxAge {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

// PrepareImageForUpload converts a local image file into a provider-ready
// content part. Eligible PNG, JPEG, and WebP images ship byte-for-byte. An
// animated GIF is reduced to its first frame, and GIF/BMP rasters are normalized
// to PNG so the durable message can be replayed through every native provider.
// They remain PNG after any size-driven downscaling; other oversized formats
// may be re-encoded as JPEG to meet the upload byte cap.
func PrepareImageForUpload(path string) (*messages.ContentPart, error) {
	data, err := images.ReadBoundedFile(path, MaxLocalImageBytes)
	if err != nil {
		return nil, err
	}
	return PrepareImageBytesForUpload(data, filepath.Base(path))
}

// PrepareImageBytesForUpload applies the portable image contract at every
// ingestion boundary, before bytes enter durable history. fileName is display
// metadata only; the format is always detected from the bytes.
func PrepareImageBytesForUpload(data []byte, fileName string) (*messages.ContentPart, error) {
	part, err := messages.ImagePart(data, fileName)
	if err != nil {
		return nil, err
	}
	return &part, nil
}

// PreparedMessageTranscriptImagesWithStore materializes the exact portable
// image bytes accepted into a durable message. Transcript thumbnails then
// remain faithful if the original path is changed or removed before the turn
// is rendered.
func PreparedMessageTranscriptImagesWithStore(msg messages.ChatMessage, store artifacts.Store) []style.Image {
	if store != nil {
		msg = msg.Clone()
		for i, part := range msg.Parts {
			if part.Artifact == nil || part.Artifact.Kind != artifacts.KindImage {
				continue
			}
			data, err := ReadImageArtifact(context.Background(), store, part.Artifact)
			if err != nil {
				continue
			}
			msg.Parts[i] = ArtifactImagePart(part.Artifact, data, part.Artifact.ImageToken)
		}
	}
	dir, err := AttachmentCacheDir()
	if err != nil {
		return nil
	}
	return preparedMessageTranscriptImagesInDir(msg, dir)
}

// InspectionTranscriptImages returns the exact image parts a tool attached to
// the model-visible result, projected as compact human-facing receipts. This
// deliberately ignores path-looking tool text: only typed media the model
// actually received earns an always-visible inspection preview.
func InspectionTranscriptImages(msg messages.ChatMessage, store artifacts.Store) []style.Image {
	if !msg.HasImages() {
		return nil
	}
	images := make([]style.Image, 0, len(msg.Parts))
	for _, part := range msg.Parts {
		partMessage := messages.ChatMessage{Parts: []messages.ContentPart{part}}
		if !partMessage.HasImages() {
			continue
		}
		prepared := PreparedMessageTranscriptImagesWithStore(partMessage, store)
		if len(prepared) == 0 {
			label := strings.TrimSpace(part.FileName)
			if label == "" && part.Artifact != nil {
				label = strings.TrimSpace(part.Artifact.Name)
			}
			if label == "" {
				label = strings.TrimSpace(part.Reference)
			}
			if label == "" {
				label = "image"
			}
			prepared = []style.Image{{Alt: label, DisplayPath: label}}
		}
		for i := range prepared {
			prepared[i].Inspection = true
			prepared[i].MaxCols = style.InspectionThumbnailCols
			prepared[i].MaxRows = style.InspectionThumbnailRows
		}
		images = append(images, prepared...)
	}
	return images
}

func preparedMessageTranscriptImagesInDir(msg messages.ChatMessage, dir string) []style.Image {
	preparedImageCacheMu.Lock()
	defer preparedImageCacheMu.Unlock()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil
	}
	images := make([]style.Image, 0, len(msg.Parts))
	for _, part := range msg.Parts {
		if part.Type != "image_base64" {
			continue
		}
		ext, ok := portableImageExtension(part.MimeType)
		if !ok {
			continue
		}
		data, err := base64.StdEncoding.DecodeString(part.ImageData)
		if err != nil || len(data) == 0 {
			continue
		}
		digest := sha256.Sum256(data)
		path := filepath.Join(dir, fmt.Sprintf("prepared-%x%s", digest, ext))
		if existing, err := os.ReadFile(path); err != nil || !bytes.Equal(existing, data) {
			if err := os.WriteFile(path, data, 0o600); err != nil {
				continue
			}
		}
		label := strings.TrimSpace(part.FileName)
		if label == "" {
			label = "attachment" + ext
		}
		img, ok := markdown.ResolveLocalImage(path, label, dir)
		if !ok {
			continue
		}
		img.DisplayPath = label
		images = append(images, img)
	}
	return images
}

func portableImageExtension(mimeType string) (string, bool) {
	if idx := strings.IndexByte(mimeType, ';'); idx >= 0 {
		mimeType = mimeType[:idx]
	}
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "image/png":
		return ".png", true
	case "image/jpeg", "image/jpg":
		return ".jpg", true
	case "image/webp":
		return ".webp", true
	default:
		return "", false
	}
}
