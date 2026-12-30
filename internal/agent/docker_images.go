package agent

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

const (
	keptVersions = 5 // of each app, among those the panel can go back to
	keptOlder    = 2 // of each image in use, for deploys from elsewhere
)

type imageInfo struct {
	ID          string `json:"Id"`
	RepoTags    []string
	RepoDigests []string
	Created     int64
	Size        int64
}

// splitImage takes the version off an image's name.
func splitImage(name string) (repo, tag string) {
	name, _, _ = strings.Cut(name, "@")
	if i := strings.LastIndexByte(name, ':'); i > strings.LastIndexByte(name, '/') {
		return name[:i], name[i+1:]
	}
	return name, ""
}

// sortImages gives each image its reason to stay. inUse has the image of each
// container, running or not, by ID. versions are those that apps can go back to.
func sortImages(l []imageInfo, inUse map[string]bool, versions map[string]bool) []wire.DockerImage {
	// Docker gives all of this in another order each time, and a list that
	// changes between a preview and its confirmation is refused.
	slices.SortFunc(l, func(a, b imageInfo) int { return cmp.Or(cmp.Compare(b.Created, a.Created), cmp.Compare(a.ID, b.ID)) })
	for _, x := range l {
		slices.Sort(x.RepoTags)
		slices.Sort(x.RepoDigests)
	}
	used := map[string]int{} // how many older ones of a used name stay
	for _, x := range l {
		for _, n := range x.RepoTags {
			if repo, _ := splitImage(n); inUse[x.ID] && repo != "<none>" {
				used[repo] = -1 // until the one in use has come by
			}
		}
	}
	out, stays := []wire.DockerImage{}, map[string]bool{}
	for _, x := range l {
		d := wire.DockerImage{ID: x.ID, Names: []string{}, Bytes: x.Size, At: x.Created, Used: inUse[x.ID], Local: true}
		if d.Used {
			d.Keep = "A container uses it"
		}
		for _, n := range x.RepoDigests {
			if repo, _ := splitImage(n); repo != "<none>" {
				d.Local = false
				if len(x.RepoTags) == 0 { // pulled by digest, or its tag moved on
					d.Names = append(d.Names, repo)
				}
			}
		}
		for _, n := range x.RepoTags {
			repo, tag := splitImage(n)
			if repo == "<none>" {
				continue
			}
			d.Names = append(d.Names, n)
			older, known := used[repo]
			switch {
			case d.Used:
				used[repo] = max(0, older)
			case d.Keep != "" || !known && !versions[tag]:
			case versions[tag]:
				d.Keep = "An app can go back to this version"
			case older < 0:
				d.Keep = "It is newer than the one in use"
			case older < keptOlder:
				used[repo]++
				d.Keep = "One of the last versions before the one in use"
			}
			if d.Keep != "" && tag != "latest" {
				stays[tag] = true
			}
		}
		out = append(out, d)
	}
	// What an app runs only for a moment, such as its migrations, has the
	// version of the rest.
	for i, d := range out {
		for _, n := range d.Names {
			if _, tag := splitImage(n); d.Keep == "" && stays[tag] {
				out[i].Keep = "It belongs to a version that stays"
			}
		}
	}
	return out
}

func (a *Agent) dockerImages(ctx context.Context) (*wire.DockerImages, error) {
	var l []imageInfo
	if err := dockerAPI(ctx, "GET", "/images/json", &l); err != nil {
		return nil, err
	}
	// Every container counts, also stopped ones and those of a migration.
	var cs []struct{ ImageID string }
	if err := dockerAPI(ctx, "GET", "/containers/json?all=1", &cs); err != nil {
		return nil, err
	}
	inUse, versions := map[string]bool{}, map[string]bool{}
	for _, c := range cs {
		inUse[c.ImageID] = true
	}
	ds, err := os.ReadDir(a.dockerState(""))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	for _, d := range ds {
		seen := []string{}
		for _, r := range slices.Backward(a.dockerHistory(d.Name())) {
			if r.Version != "" && !slices.Contains(seen, r.Version) && len(seen) < keptVersions {
				seen = append(seen, r.Version)
				versions[r.Version] = true
			}
		}
	}
	out := &wire.DockerImages{Images: sortImages(l, inUse, versions)}
	var df struct {
		BuildCache []struct {
			Size          int64
			InUse, Shared bool
		}
	}
	if dockerAPI(ctx, "GET", "/system/df?type=build-cache", &df) == nil { // older ones can't tell
		for _, b := range df.BuildCache {
			if !b.InUse && !b.Shared {
				out.Cache += b.Size
			}
		}
	}
	return out, nil
}

func (a *Agent) dockerClean(ctx context.Context, r wire.DockerClean, emit func(any) error) (*wire.DockerCleaned, error) {
	unlock, err := a.lock("docker-images")
	if err != nil {
		return nil, err
	}
	defer unlock()
	// A deploy fetches images before a container uses them.
	ds, _ := os.ReadDir(a.dockerState(""))
	for _, d := range ds {
		unlock, err := a.lock("docker/" + d.Name())
		if err != nil {
			return nil, err
		}
		defer unlock()
	}
	now, err := a.dockerImages(ctx)
	if err != nil {
		return nil, err
	}
	out, before := &wire.DockerCleaned{}, dockerFree(ctx)
	err = timed(emit, "Remove old images", func(line func(string)) error {
		for _, x := range now.Images {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if x.Keep != "" || !slices.Contains(r.IDs, x.ID) {
				continue
			}
			name := x.ID[:min(19, len(x.ID))]
			targets := slices.DeleteFunc(slices.Clone(x.Names), func(n string) bool { _, tag := splitImage(n); return tag == "" })
			if len(targets) > 0 {
				name = strings.Join(targets, ", ")
			} else {
				targets = []string{x.ID}
			}
			// Without force, so Docker itself refuses one that something uses.
			var failed error
			for _, t := range targets {
				if err := dockerAPI(ctx, "DELETE", "/images/"+url.PathEscape(t), nil); err != nil {
					failed = err
				}
			}
			if failed != nil {
				line(name + " stays: " + failed.Error())
				continue
			}
			out.Images++
			line("Removed " + name)
		}
		return nil
	})
	if err == nil && r.Cache {
		err = timed(emit, "Clear what building left", func(line func(string)) error {
			return dockerAPI(ctx, "POST", "/build/prune?all=true", nil)
		})
	}
	if err != nil {
		return nil, err
	}
	out.Freed = max(0, dockerFree(ctx)-before)
	return out, timed(emit, "Look at the disk", func(line func(string)) error {
		line(fmt.Sprintf("%d images removed, %d MB freed", out.Images, out.Freed>>20))
		return nil
	})
}

// dockerFree is the free space where Docker keeps its images.
func dockerFree(ctx context.Context) int64 {
	var in struct{ DockerRootDir string }
	if dockerAPI(ctx, "GET", "/info", &in) != nil {
		return 0
	}
	var st unix.Statfs_t
	if unix.Statfs(in.DockerRootDir, &st) != nil {
		return 0
	}
	return int64(st.Bavail) * int64(st.Bsize)
}
