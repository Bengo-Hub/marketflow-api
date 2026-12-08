package adsmanager

import "context"

// thumbnailer is the Meta client's video thumbnail read. Kept out of Graph so the launch fakes
// need not grow; a Graph without it sends the creative without one.
type thumbnailer interface {
	VideoThumbnail(ctx context.Context, token, videoID string) (string, error)
}

// thumbnailFor is the picture a video creative shows before it plays: the plan's own when it has
// one, else the one Meta made for the uploaded video. Meta refuses a video creative without it
// (decision 280). An error, such as a video still processing, is retried by the launch.
func thumbnailFor(ctx context.Context, g Graph, token, videoID, have string) (string, error) {
	if have != "" {
		return have, nil
	}
	t, ok := g.(thumbnailer)
	if !ok {
		return "", nil
	}
	return t.VideoThumbnail(ctx, token, videoID)
}
