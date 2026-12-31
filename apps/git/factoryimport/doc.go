// Package factoryimport copies the repositories of Hanzo Factory (git.hanzo.ai) into the
// objects store apps/git reads (apps/git/objects): each repository is fetched over the
// git protocol, as one pack, and every ref is copied. It reads Hanzo Factory and writes the
// store; it never touches Hanzo Factory's own copy and switches no traffic.
package factoryimport
