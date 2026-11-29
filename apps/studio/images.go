package studio

// images.go — what image.edit may be handed.
//
// An edit sends the person's own Library pictures to a model, so what a model can
// read as a picture is checked here, once, and refused with a problem that names the
// item BEFORE the run is made: a refused edit holds no estimate, is debited nothing
// and asks no model. A step that names its inputs by another step's output cannot be
// read at create, so the same check is made when its run reaches it (dataURLs),
// still ahead of the model call, and a part is only debited after one.
//
// The type is the one the BYTES say (detect), never the item's `mime`, which is
// what its uploader claimed and the Library does not verify.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"
)

// editMaxBytes is the most one input of an edit may hold: the Library's own
// whole-file bound (putMax, library_put), so an input is never larger than a
// file the Library takes in one piece. Eight inputs of it, base64, are what one
// edit request can carry.
const editMaxBytes = putMax

// editTypes are the picture types a model reads as an edit input. SVG is script
// and markup, GIF is animation, and neither is a raster a model edits.
var editTypes = []string{"image/png", "image/jpeg", "image/webp"}

// sniffLen is how much of a file names its type: detect reads at most the first
// twelve bytes.
const sniffLen = 512

// editIDs is the Library items a step's `images` names: one id or a list of 1 to 8.
func editIDs(v any) ([]string, bool) {
	var ids []string
	switch t := v.(type) {
	case string:
		ids = []string{t}
	case []any:
		for _, x := range t {
			if id, ok := x.(string); ok {
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 || len(ids) > 8 {
		return nil, false
	}
	return ids, true
}

// editInput judges one item as an edit input: what is wrong with it, or "". size
// is its bytes and sniffed the type those bytes name ("" when unknown).
func editInput(it Item, size int64, sniffed string) string {
	switch {
	case it.Kind != "image":
		return fmt.Sprintf("item %s is not an image", it.ID)
	case size > editMaxBytes:
		return fmt.Sprintf("item %s is %d bytes: an image to edit is at most %d MiB", it.ID, size, editMaxBytes>>20)
	case !slices.Contains(editTypes, sniffed):
		return fmt.Sprintf("item %s is %s: an image to edit is a PNG, JPEG or WebP", it.ID, or(sniffed, "not a picture"))
	}
	return ""
}

// head reads the first bytes of an item, enough to name its type.
func (s *state) head(ctx context.Context, it Item) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, it.URL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", sniffLen-1))
	resp, err := (&http.Client{Timeout: time.Minute}).Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("read %s: the store answered %d", it.ID, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, sniffLen))
}

// checkEdits refuses a run whose image.edit steps name an input a model cannot
// edit. It reads only what the graph and input state: an id that comes from
// another step's output is left to dataURLs.
func (s *state) checkEdits(ctx context.Context, g Graph, input map[string]any) error {
	for _, st := range g.Steps {
		if st.Op != "image.edit" {
			continue
		}
		v, err := (scope{input: input}).resolve(st.With["images"])
		if err != nil {
			continue
		}
		ids, ok := editIDs(v)
		if !ok {
			continue
		}
		for _, id := range ids {
			if !assetID.MatchString(id) {
				continue
			}
			it, err := s.readable(ctx, id)
			if err != nil {
				return unprocessable("item %s is not one you may use", id)
			}
			var sniffed string
			if it.Kind == "image" && it.Bytes <= editMaxBytes {
				b, err := s.head(ctx, it)
				if err != nil {
					return err
				}
				sniffed = detect(b)
			}
			if bad := editInput(it, it.Bytes, sniffed); bad != "" {
				return unprocessable("%s", bad)
			}
		}
	}
	return nil
}
