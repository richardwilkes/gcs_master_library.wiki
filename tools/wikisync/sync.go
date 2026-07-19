//go:build ignore

// Command sync copies the GCS User Guide markdown out of the gcs_master_library repo and into this wiki repo,
// transforming it so it renders correctly as a GitHub wiki.
//
// Why a transform is needed: GitHub wikis (Gollum) flatten the page namespace. Every *.md file is published as a
// page addressed by its filename slug alone -- the subdirectory is discarded from the URL, and an explicit ".md"
// extension makes GitHub serve the raw blob as plain text instead of rendering it. The source guide, however, uses
// real subfolders (e.g. "Scripting/") with relative links so it renders correctly inside the GCS application. This
// tool reconciles the two: it flattens files to the wiki root and rewrites every intra-guide link to the bare slug.
//
// Usage:
//
//	go run sync.go                 # shallow-clone the master library, sync into the current directory
//	go run sync.go -src <dir>      # use an existing checkout (repo root or the "User Guide" dir) as the source
//	go run sync.go -dst <dir>      # write into a different wiki repo checkout (default: current directory)
//	go run sync.go -dry            # report what would change without touching the destination
//
// The destination must be a git checkout (guards against running in the wrong place); review the result with
// `git diff` before committing.
package main

import (
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// slugOverrides maps a source-relative path (using "/" separators, including the ".md" extension) to the exact wiki
// page title it should be published under. Use this when the automatic collision handling picks a name you don't
// like. Avoid parentheses in titles: an unescaped ")" terminates a markdown link early.
var slugOverrides = map[string]string{
	// The Scripting object reference for equipment collides with the top-level user-guide "Equipment" page. By
	// default it is auto-renamed to "Scripting Equipment"; uncomment to choose a different title.
	// "Scripting/Equipment.md": "Equipment Object",
}

const masterLibraryRepo = "https://github.com/richardwilkes/gcs_master_library"

// userGuideSubpath is where the guide lives inside the master library repo.
var userGuideSubpath = filepath.Join("Library", "Markdown", "User Guide")

// linkRe matches an inline markdown link or image: the "](" ... ")" portion, captured as prefix, target, suffix.
var linkRe = regexp.MustCompile(`(!?\[[^\]]*\]\()([^)]+)(\))`)

// schemeRe detects an absolute URL (has a scheme) or a protocol-relative URL, which must be left untouched.
var schemeRe = regexp.MustCompile(`^([a-zA-Z][a-zA-Z0-9+.\-]*:|//)`)

func main() {
	src := flag.String("src", "", "source: master library checkout, or the User Guide dir (default: shallow-clone)")
	dst := flag.String("dst", ".", "destination wiki repo checkout")
	dry := flag.Bool("dry", false, "report what would change without writing anything")
	force := flag.Bool("force", false, "allow a destination that is not a git checkout")
	flag.Parse()

	if err := run(*src, *dst, *dry, *force); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(src, dst string, dry, force bool) error {
	dstDir, err := filepath.Abs(dst)
	if err != nil {
		return err
	}
	if !force {
		if _, statErr := os.Stat(filepath.Join(dstDir, ".git")); statErr != nil {
			return fmt.Errorf("destination %q is not a git checkout (use -force to override)", dstDir)
		}
	}

	srcDir, cleanup, err := resolveSource(src)
	if err != nil {
		return err
	}
	defer cleanup()

	mdFiles, assets, err := scanSource(srcDir)
	if err != nil {
		return err
	}
	if len(mdFiles) == 0 {
		return fmt.Errorf("no markdown files found under %q", srcDir)
	}

	slugByRel, renames, err := buildSlugMap(mdFiles)
	if err != nil {
		return err
	}

	if !dry {
		if err = cleanDestination(dstDir); err != nil {
			return err
		}
	}

	rewritten := 0
	for _, rel := range mdFiles {
		raw, readErr := os.ReadFile(filepath.Join(srcDir, filepath.FromSlash(rel)))
		if readErr != nil {
			return readErr
		}
		out, n := rewriteLinks(string(raw), path.Dir(rel), slugByRel, srcDir)
		rewritten += n
		outPath := filepath.Join(dstDir, slugByRel[rel]+".md")
		if dry {
			fmt.Printf("page  %-40s -> %s (%d links)\n", rel, filepath.Base(outPath), n)
			continue
		}
		if err = os.WriteFile(outPath, []byte(out), 0o644); err != nil {
			return err
		}
	}

	for _, rel := range assets {
		from := filepath.Join(srcDir, filepath.FromSlash(rel))
		to := filepath.Join(dstDir, filepath.FromSlash(rel))
		if dry {
			fmt.Printf("asset %s\n", rel)
			continue
		}
		if err = copyFile(from, to); err != nil {
			return err
		}
	}

	if len(renames) > 0 {
		fmt.Println("\nrenamed to avoid slug collisions:")
		for _, r := range renames {
			fmt.Printf("  %-40s -> %s\n", r.rel, r.slug)
		}
	}
	verb := "synced"
	if dry {
		verb = "would sync"
	}
	fmt.Printf("\n%s %d pages and %d assets, rewrote %d links\n", verb, len(mdFiles), len(assets), rewritten)
	return nil
}

// resolveSource returns the absolute path to the "User Guide" directory, cloning the master library to a temp dir if
// no source was supplied. The returned cleanup removes any temp clone.
func resolveSource(src string) (dir string, cleanup func(), err error) {
	cleanup = func() {}
	if src == "" {
		tmp, mkErr := os.MkdirTemp("", "gcs-master-library-")
		if mkErr != nil {
			return "", cleanup, mkErr
		}
		cleanup = func() { os.RemoveAll(tmp) }
		fmt.Printf("cloning %s ...\n", masterLibraryRepo)
		cmd := exec.Command("git", "clone", "--depth", "1", masterLibraryRepo, tmp)
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		if runErr := cmd.Run(); runErr != nil {
			cleanup()
			return "", func() {}, fmt.Errorf("clone failed: %w", runErr)
		}
		return filepath.Join(tmp, userGuideSubpath), cleanup, nil
	}

	abs, absErr := filepath.Abs(src)
	if absErr != nil {
		return "", cleanup, absErr
	}
	// Accept either the repo root (contains the User Guide subpath) or the User Guide dir itself.
	if info, statErr := os.Stat(filepath.Join(abs, userGuideSubpath)); statErr == nil && info.IsDir() {
		return filepath.Join(abs, userGuideSubpath), cleanup, nil
	}
	return abs, cleanup, nil
}

// scanSource walks the source guide, returning sorted "/"-separated relative paths for markdown pages and for all
// other files (assets such as images), excluding VCS metadata and macOS noise.
func scanSource(srcDir string) (mdFiles, assets []string, err error) {
	err = filepath.WalkDir(srcDir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == ".DS_Store" {
			return nil
		}
		rel, relErr := filepath.Rel(srcDir, p)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		if strings.EqualFold(path.Ext(rel), ".md") {
			mdFiles = append(mdFiles, rel)
		} else {
			assets = append(assets, rel)
		}
		return nil
	})
	sort.Strings(mdFiles)
	sort.Strings(assets)
	return mdFiles, assets, err
}

type rename struct{ rel, slug string }

// buildSlugMap assigns each markdown page a unique wiki slug. Shallower files claim their plain basename first, so
// top-level pages keep their short names and deeper files are disambiguated on collision (first by prefixing the
// parent directory, then by flattening the whole path). Explicit slugOverrides win over everything.
func buildSlugMap(mdFiles []string) (map[string]string, []rename, error) {
	ordered := append([]string(nil), mdFiles...)
	sort.SliceStable(ordered, func(i, j int) bool {
		di, dj := strings.Count(ordered[i], "/"), strings.Count(ordered[j], "/")
		if di != dj {
			return di < dj
		}
		return ordered[i] < ordered[j]
	})

	slugByRel := make(map[string]string, len(ordered))
	used := make(map[string]string, len(ordered)) // slug -> rel that claimed it
	var renames []rename
	for _, rel := range ordered {
		base := strings.TrimSuffix(path.Base(rel), path.Ext(rel))
		slug := base
		renamed := false
		if ov, ok := slugOverrides[rel]; ok {
			slug, renamed = ov, ov != base
		} else if _, taken := used[slug]; taken {
			renamed = true
			parent := path.Base(path.Dir(rel))
			slug = parent + " " + base
			if _, taken = used[slug]; taken {
				slug = strings.ReplaceAll(strings.TrimSuffix(rel, path.Ext(rel)), "/", " ")
			}
		}
		if other, taken := used[slug]; taken {
			return nil, nil, fmt.Errorf("slug %q wanted by both %q and %q; add a slugOverrides entry", slug, other, rel)
		}
		used[slug] = rel
		slugByRel[rel] = slug
		if renamed {
			renames = append(renames, rename{rel: rel, slug: slug})
		}
	}
	return slugByRel, renames, nil
}

// rewriteLinks rewrites every intra-guide markdown link and image in the content of a page located at curDir
// (its "/"-separated directory relative to the source root). It returns the transformed text and the number of
// links it changed. Fenced code blocks are left untouched.
func rewriteLinks(content, curDir string, slugByRel map[string]string, srcDir string) (string, int) {
	if curDir == "." {
		curDir = ""
	}
	changed := 0
	var b strings.Builder
	inFence := false
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inFence = !inFence
		}
		if !inFence {
			line = linkRe.ReplaceAllStringFunc(line, func(m string) string {
				sub := linkRe.FindStringSubmatch(m)
				target := sub[2]
				// Preserve an optional link title: `](url "title")`. Raw spaces only appear before a title because
				// real path spaces are written as %20 in this content.
				rest := ""
				if sp := strings.IndexByte(target, ' '); sp >= 0 {
					target, rest = target[:sp], target[sp:]
				}
				newTarget, ok := resolveTarget(target, curDir, slugByRel, srcDir)
				if ok {
					changed++
				}
				return sub[1] + newTarget + rest + sub[3]
			})
		}
		b.WriteString(line)
		if i < len(lines)-1 {
			b.WriteByte('\n')
		}
	}
	return b.String(), changed
}

// resolveTarget maps a single link target to its wiki form. It returns the rewritten target and whether it changed.
// Targets that are absolute URLs, pure fragments, or that don't resolve to a known source file are returned as-is.
func resolveTarget(target, curDir string, slugByRel map[string]string, srcDir string) (string, bool) {
	if target == "" || strings.HasPrefix(target, "#") || schemeRe.MatchString(target) {
		return target, false
	}
	urlPart, frag := target, ""
	if h := strings.IndexByte(target, '#'); h >= 0 {
		urlPart, frag = target[:h], target[h:]
	}
	raw, err := url.PathUnescape(urlPart)
	if err != nil {
		raw = urlPart
	}
	resolved := path.Clean(path.Join(curDir, raw))

	// A page link (the source omits the ".md" extension, but tolerate it if present).
	key := resolved
	if path.Ext(key) != ".md" {
		key += ".md"
	}
	if slug, ok := slugByRel[key]; ok {
		out := url.PathEscape(slug) + frag
		return out, out != target
	}

	// An asset link (image, etc.): keep its path, now relative to the flattened wiki root.
	if path.Ext(resolved) != "" {
		if _, statErr := os.Stat(filepath.Join(srcDir, filepath.FromSlash(resolved))); statErr == nil {
			out := escapePath(resolved) + frag
			return out, out != target
		}
	}
	return target, false
}

// escapePath percent-escapes each segment of a "/"-separated path while preserving the separators.
func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i, seg := range parts {
		parts[i] = url.PathEscape(seg)
	}
	return strings.Join(parts, "/")
}

// cleanDestination removes the previously synced content (top-level pages, the legacy Scripting folder, and the
// images tree) so stale pages don't linger. The git checkout itself and this tool are left in place.
func cleanDestination(dstDir string) error {
	entries, err := os.ReadDir(dstDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		switch {
		case e.IsDir() && (e.Name() == "Scripting" || e.Name() == "images"):
			if err = os.RemoveAll(filepath.Join(dstDir, e.Name())); err != nil {
				return err
			}
		case !e.IsDir() && strings.EqualFold(path.Ext(e.Name()), ".md"):
			if err = os.Remove(filepath.Join(dstDir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func copyFile(from, to string) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(to)
	if err != nil {
		return err
	}
	if _, err = io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
