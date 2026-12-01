// Command releasecatalog stages stable tags and reconciles their publication times.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const filename = "tunnel_client_releases.yaml"
const repository = "repos/openai/tunnel-client"

const number = `(0|[1-9][0-9]*)`
const stablePattern = number + `\.` + number + `\.` + number

var stableVersion = regexp.MustCompile("^" + stablePattern + "$")
var sourceVersion = regexp.MustCompile("^" + stablePattern + `(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)

// These published tags predate the plain vX.Y.Z tag contract.
var historicalTags = map[string]string{
	"v.0.0.3":                          "0.0.3",
	"v.0.0.4":                          "0.0.4",
	"v.0.0.5":                          "0.0.5",
	"v0.0.6--context-conduit-saphire":  "0.0.6",
	"v0.0.7--context-conduit-sapphire": "0.0.7",
	"v0.0.8--context-conduit-emerald":  "0.0.8",
	"v0.0.9--context-conduit-topaz":    "0.0.9",
}

type catalog struct {
	Latest   string            `yaml:"latest_stable"`
	Pending  string            `yaml:"pending_stable,omitempty"`
	Releases map[string]string `yaml:"releases"`
}

type release struct {
	Tag         string `json:"tag_name"`
	PublishedAt string `json:"published_at"`
	Draft       bool   `json:"draft"`
	Prerelease  bool   `json:"prerelease"`
}

func versionForTag(tag string) (string, error) {
	if version, ok := historicalTags[tag]; ok {
		return version, nil
	}
	if version, ok := strings.CutPrefix(tag, "v"); ok && stableVersion.MatchString(version) {
		return version, nil
	}
	return "", fmt.Errorf("unrecognized stable release tag %q", tag)
}

func (c catalog) validate() error {
	if _, ok := c.Releases[c.Latest]; !ok {
		return fmt.Errorf("latest_stable %q needs a published release", c.Latest)
	}
	if c.Pending != "" && (!stableVersion.MatchString(c.Pending) || c.Releases[c.Pending] != "") {
		return fmt.Errorf("pending_stable %q must be an unpublished stable version", c.Pending)
	}
	for version, date := range c.Releases {
		stamp, err := time.Parse(time.RFC3339, date)
		if !stableVersion.MatchString(version) || err != nil || stamp.UTC().Format(time.RFC3339) != date {
			return fmt.Errorf("invalid stable release %q or UTC publication time %q", version, date)
		}
	}
	return nil
}

// A stable source stamp precedes publication. A dev/RC build never advances the catalog.
func (c catalog) pendingFor(source string) string {
	if stableVersion.MatchString(source) && c.Releases[source] == "" {
		return source
	}
	return ""
}

func (c catalog) checkSource(source string) error {
	if !sourceVersion.MatchString(source) || strings.Contains(source, "--") {
		return fmt.Errorf("unsupported release version %q", source)
	}
	if want := c.pendingFor(source); c.Pending != want {
		return fmt.Errorf("%s: source VERSION %s requires pending_stable %q, found %q", filename, source, want, c.Pending)
	}
	return nil
}

func (c catalog) checkTag(source, tag string) error {
	if tag != "v"+source {
		return fmt.Errorf("tag %s does not match source VERSION %s", tag, source)
	}
	if err := c.checkSource(source); err != nil {
		return err
	}
	if stableVersion.MatchString(source) && c.Pending != source {
		return fmt.Errorf("stable tag %s must point to its reviewed pending_stable stamp", tag)
	}
	return nil
}

func publishedCatalog(latest release, history io.Reader, source, requiredTag string) (catalog, error) {
	result := catalog{Releases: make(map[string]string)}
	var err error
	result.Latest, err = versionForTag(latest.Tag)
	if err != nil || latest.Draft || latest.Prerelease || latest.PublishedAt == "" {
		return catalog{}, fmt.Errorf("invalid latest stable GitHub release %q", latest.Tag)
	}
	decoder := json.NewDecoder(history)
	foundRequired := requiredTag == ""
	for {
		var r release
		if err := decoder.Decode(&r); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return catalog{}, err
		}
		if r.Draft || r.Prerelease {
			continue
		}
		version, err := versionForTag(r.Tag)
		if err != nil {
			return catalog{}, err
		}
		if _, exists := result.Releases[version]; exists {
			return catalog{}, fmt.Errorf("multiple published releases claim %s", version)
		}
		result.Releases[version] = r.PublishedAt
		foundRequired = foundRequired || r.Tag == requiredTag
	}
	if !foundRequired {
		return catalog{}, fmt.Errorf("stable tag %s has no published release", requiredTag)
	}
	if result.Releases[result.Latest] != latest.PublishedAt {
		return catalog{}, fmt.Errorf("GitHub latest %s and the paginated release history disagree; retry", latest.Tag)
	}
	result.Pending = result.pendingFor(source)
	return result, result.validate()
}

func githubReleaseData(source, requiredTag string) (catalog, error) {
	const fields = "{tag_name,published_at,prerelease,draft}"
	query := func(args ...string) ([]byte, error) {
		cmd := exec.Command("gh", append([]string{"api"}, args...)...)
		cmd.Stderr = os.Stderr
		return cmd.Output()
	}
	latestJSON, err := query(repository+"/releases/latest", "--jq", fields)
	if err != nil {
		return catalog{}, err
	}
	var latest release
	if err := json.Unmarshal(latestJSON, &latest); err != nil {
		return catalog{}, err
	}
	history, err := query("--paginate", repository+"/releases?per_page=100", "--jq", ".[] | "+fields)
	if err != nil {
		return catalog{}, err
	}
	return publishedCatalog(latest, bytes.NewReader(history), source, requiredTag)
}

func load(path string) (catalog, error) {
	input, err := os.ReadFile(path)
	if err != nil {
		return catalog{}, err
	}
	var c catalog
	decoder := yaml.NewDecoder(bytes.NewReader(input))
	decoder.KnownFields(true)
	if err := decoder.Decode(&c); err != nil {
		return catalog{}, err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return catalog{}, errors.New("expected exactly one release catalog")
	}
	return c, c.validate()
}

func save(path string, c catalog) error {
	temp, err := os.CreateTemp(filepath.Dir(path), ".release-catalog-*")
	if err != nil {
		return err
	}
	defer func() {
		_ = temp.Close()
		_ = os.Remove(temp.Name())
	}()
	encoder := yaml.NewEncoder(temp)
	encoder.SetIndent(2)
	if err := encoder.Encode(c); err != nil {
		return err
	}
	if err := encoder.Close(); err != nil {
		return err
	}
	if err := temp.Chmod(0o644); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(temp.Name(), path)
}

func run(root string, args []string, fetch func(source, requiredTag string) (catalog, error)) error {
	if len(args) == 0 {
		return errors.New("expected check, tag TAG, stage VERSION, sync, or verify [PUBLISHED_TAG]")
	}
	path := filepath.Join(root, filename)
	stamp, err := os.ReadFile(filepath.Join(root, "pkg/version/VERSION"))
	if err != nil {
		return err
	}
	source := strings.TrimSpace(string(stamp))
	c, err := load(path)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	switch {
	case args[0] == "check" && len(args) == 1:
		return c.checkSource(source)
	case args[0] == "tag" && len(args) == 2:
		return c.checkTag(source, args[1])
	case args[0] == "stage" && len(args) == 2:
		target := args[1]
		c.Pending = c.pendingFor(target)
		if err := c.checkSource(target); err != nil {
			return err
		}
		return save(path, c)
	case args[0] == "sync" && len(args) == 1, args[0] == "verify" && len(args) <= 2:
		var requiredTag string
		if len(args) == 2 {
			requiredTag = args[1]
		}
		published, err := fetch(source, requiredTag)
		if err != nil {
			return err
		}
		if err := published.checkSource(source); err != nil {
			return err
		}
		if args[0] == "sync" {
			return save(path, published)
		}
		if c.Latest != published.Latest || c.Pending != published.Pending || !maps.Equal(c.Releases, published.Releases) {
			return fmt.Errorf("%s differs from published GitHub Releases; run make sync-release-catalog, commit the catalog, then rerun this check", filename)
		}
		return nil
	default:
		return fmt.Errorf("invalid arguments: %q", args)
	}
}

func main() {
	root := flag.String("root", ".", "checkout containing the catalog and pkg/version/VERSION")
	flag.Parse()
	if err := run(*root, flag.Args(), githubReleaseData); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
