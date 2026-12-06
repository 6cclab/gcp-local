package artifactregistry

type osFile struct {
	metaFile
	leaf *artReq
}

// osFiles visits standard upstreams in priority order. Apt and Yum virtual
// repositories publish a fresh index rather than forwarding member metadata.
func (a *artReq) osFiles(identity func(metaFile) string) ([]osFile, error) {
	var out []osFile
	seen := map[string]bool{}
	for _, leaf := range a.leaves() {
		if leaf.remote() {
			continue
		}
		files, err := filesWithMeta(leaf.db, leaf.repo.Name)
		if err != nil {
			return nil, err
		}
		out = mergeOSFiles(out, seen, leaf, files, identity)
	}
	return out, nil
}

func mergeOSFiles(out []osFile, seen map[string]bool, leaf *artReq, files []metaFile, identity func(metaFile) string) []osFile {
	for _, f := range files {
		key := identity(f)
		if !seen[key] {
			out = append(out, osFile{f, leaf})
			seen[key] = true
		}
	}
	return out
}
