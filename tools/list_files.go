package tools

import (
	"context"
	"slices"
	"strings"
)

const listFilesDescription = `List the directories and files directly inside one directory ` +
	`of a repository's indexed HEAD. Directories come first, each ending in /, ` +
	`then files, and each group is sorted. Paths start at the repository root.` + "\n" +
	`Set recursive to list every file under the directory instead.` + "\n" +
	`The result says how many entries there are and what it left out.`

type listFilesIn struct {
	Repo      string `json:"repo"                jsonschema:"Repository name exactly as list_repos or keyword_search shows it, such as github.com/org/name."`
	Path      string `json:"path,omitempty"      jsonschema:"Directory to list, such as internal/config. Omit for the repository root."`
	Revision  string `json:"revision,omitempty"  jsonschema:"HEAD, the default branch or the indexed commit, as list_repos shows them. The index holds no other revision. Omit for HEAD."`
	Recursive bool   `json:"recursive,omitempty" jsonschema:"List every file under path, at any depth, instead of its direct children."`
}

func listFiles(ctx context.Context, c call, in listFilesIn) (reply, error) {
	if in.Repo == "" {
		return reply{}, fixable("repo is required")
	}

	err := c.index.Revision(ctx, in.Repo, in.Revision)
	if err != nil {
		return reply{}, err
	}

	prefix := strings.Trim(in.Path, "/")
	if prefix == "." {
		prefix = ""
	}

	if prefix != "" {
		prefix += "/"
	}

	paths, err := c.index.Paths(ctx, in.Repo, prefix)
	if err != nil {
		return reply{}, err
	}

	if in.Recursive {
		return renderPaths(in.Repo, prefix, paths, c.limits), nil
	}

	dirs, files := children(prefix, paths.Paths)

	return renderDir(in.Repo, prefix, dirs, files, paths, c.limits), nil
}

// children derives the directories inside prefix from the paths under it,
// because Zoekt indexes files and no directories.
func children(prefix string, paths []string) ([]string, []string) {
	var dirs, files []string

	for _, p := range paths {
		rest, ok := strings.CutPrefix(p, prefix)
		if !ok || rest == "" {
			continue
		}

		if i := strings.IndexByte(rest, '/'); i >= 0 {
			dirs = append(dirs, prefix+rest[:i+1])
		} else {
			files = append(files, p)
		}
	}

	slices.Sort(dirs)
	slices.Sort(files)

	return slices.Compact(dirs), files
}
