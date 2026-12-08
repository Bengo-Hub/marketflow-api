package adsmanager

import (
	"context"
	"errors"
	"testing"
)

type thumbGraph struct {
	fakeGraph
	uri string
	err error
}

func (g *thumbGraph) VideoThumbnail(_ context.Context, token, videoID string) (string, error) {
	if token != "tok" || videoID != "v1" {
		return "", errors.New("wrong video")
	}
	return g.uri, g.err
}

// The plan's own thumbnail is kept; otherwise Meta's is read, and its error goes to the retry.
func TestThumbnailFor(t *testing.T) {
	ctx := context.Background()
	g := &thumbGraph{uri: "https://t/meta.jpg"}
	if u, _ := thumbnailFor(ctx, g, "tok", "v1", "https://own.jpg"); u != "https://own.jpg" {
		t.Fatalf("own thumbnail replaced: %q", u)
	}
	if u, err := thumbnailFor(ctx, g, "tok", "v1", ""); err != nil || u != "https://t/meta.jpg" {
		t.Fatalf("meta thumbnail: %q %v", u, err)
	}
	g.err = errors.New("processing")
	if _, err := thumbnailFor(ctx, g, "tok", "v1", ""); err == nil {
		t.Fatal("a processing video must be retried")
	}
}
