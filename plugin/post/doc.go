// Command post is the post & channel app's plugin binary (/v1/post, /v1/channel).
// The host (cmd/cloud) starts or embeds it and routes the app's prefixes to it;
// it serves the app through cloud.Listen and links only that app's own graph.
package main
