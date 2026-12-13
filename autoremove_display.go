package main

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
)

type cleanupImage struct {
	ID       string
	RepoTags []string
	Size     int64
}

func cleanupSize(n int64) string {
	if n >= 1000000000 {
		return fmt.Sprintf("%.2f GB", float64(n)/1000000000)
	}
	if n >= 1000000 {
		return fmt.Sprintf("%.2f MB", float64(n)/1000000)
	}
	if n >= 1000 {
		return fmt.Sprintf("%.2f KB", float64(n)/1000)
	}
	return fmt.Sprintf("%d B", n)
}
func printCleanupImages(w io.Writer, images []cleanupImage) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "IMAGE\tSIZE\tIMAGE ID")
	var total int64
	for _, im := range images {
		tags := append([]string(nil), im.RepoTags...)
		sort.Strings(tags)
		name := strings.Join(tags, ", ")
		if name == "" || name == "<none>:<none>" {
			name = "<dangling>"
		}
		id := strings.TrimPrefix(im.ID, "sha256:")
		if len(id) > 12 {
			id = id[:12]
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", name, cleanupSize(im.Size), id)
		total += im.Size
	}
	tw.Flush()
	fmt.Fprintf(w, "%d unused images eligible for removal.\n", len(images))
	fmt.Fprintf(w, "Total image size: %s (actual reclaimed space may be lower due to shared layers).\n", cleanupSize(total))
}
func cleanupDetails(ids []string) ([]cleanupImage, error) {
	var images []cleanupImage
	for _, id := range ids {
		b, err := command("", "docker", "image", "inspect", id)
		if err != nil {
			return nil, fmt.Errorf("inspect cleanup candidate %s: %w", id, err)
		}
		var result []cleanupImage
		if err = json.Unmarshal(b, &result); err != nil {
			return nil, err
		}
		if len(result) != 1 || result[0].ID != id || result[0].Size < 0 {
			return nil, fmt.Errorf("invalid metadata for cleanup candidate %s", id)
		}
		images = append(images, result[0])
	}
	sort.Slice(images, func(i, j int) bool {
		if images[i].Size != images[j].Size {
			return images[i].Size > images[j].Size
		}
		return images[i].ID < images[j].ID
	})
	return images, nil
}
