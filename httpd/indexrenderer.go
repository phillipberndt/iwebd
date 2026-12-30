package httpd

import (
	_ "embed"
	"fmt"
	"html/template"
	"net/url"
	"path"
	"strings"
	"time"
)

//go:embed template.html
var templateRaw string

var indexTemplate = template.Must(template.New("directoryIndexPage").Parse(templateRaw))

// One entry of a directory listing
type fileContentsFragment struct {
	Name string `json:"name"`
	// URL relative to the directory, escaped, with a trailing slash for directories
	Link       string `json:"link"`
	Icon       string `json:"icon"`
	Annotation string `json:"annotation"`
	Dir        bool   `json:"dir"`
	// Whether the client may rename and delete it
	Modifiable bool `json:"modifiable"`
}

// Settings for the page's JavaScript, e.g.
//
//	{"root": "./..", "dir": "/photos/", "folderIcon": "/.well-known/icons/folder.png",
//	 "write": true, "admin": false, "dropBox": false, "expires": "2026-12-01T11:42:00Z"}
type pageConfig struct {
	// URL of "/", relative to the page
	Root string `json:"root"`
	// The listed directory, relative to "/"
	Dir        string `json:"dir"`
	FolderIcon string `json:"folderIcon"`
	Write      bool   `json:"write"`
	Admin      bool   `json:"admin"`
	DropBox    bool   `json:"dropBox"`
	// For share guests, when their link stops working
	Expires string `json:"expires,omitempty"`
}

// Used for displaying a directory index, or with dropBox the drop box page.
func renderDirectoryIndexPage(a *access, dirName string, files []fileContentsFragment, dropBox bool) string {
	type TemplateInputDirComponent struct {
		Link string
		Name string
	}
	type TemplateInput struct {
		Heading         string
		DirName         string
		DirLink         string
		FolderName      string
		ParentLink      string // Relative to "/", "" for "/" itself
		RelativeRootDir string
		DirComponents   []TemplateInputDirComponent
		Files           []fileContentsFragment
		Read            bool
		Write           bool
		Admin           bool
		DropBox         bool
		Big             bool
		Config          pageConfig
	}

	// "/foo/bar/" has components "", "foo", "bar"
	splitDirName := strings.Split(strings.TrimSuffix(dirName, "/"), "/")
	relativeRootDir := "." + strings.Repeat("/..", len(splitDirName)-1)
	var components []TemplateInputDirComponent
	link := ""
	for i, part := range splitDirName {
		link += url.PathEscape(part) + "/"
		name := part
		if i == 0 {
			name = a.title
		}
		components = append(components, TemplateInputDirComponent{Link: link, Name: name})
	}

	parentLink := ""
	if len(components) > 1 {
		parentLink = components[len(components)-2].Link
	}

	heading := "Directory Index for " + dirName
	if a.session != nil || dropBox {
		heading = a.title
		if dirName != "/" {
			heading += ": " + strings.Trim(dirName, "/")
		}
	}
	folderName := path.Base(dirName)
	if dirName == "/" {
		folderName = a.title
	}

	input := TemplateInput{
		Heading:         heading,
		DirName:         dirName,
		DirLink:         link,
		FolderName:      folderName,
		ParentLink:      parentLink,
		RelativeRootDir: relativeRootDir,
		DirComponents:   components,
		Files:           files,
		Read:            a.read,
		Write:           a.write,
		Admin:           a.admin,
		DropBox:         dropBox,
		Big:             dropBox || (a.write && len(files) == 0),
		Config: pageConfig{
			Root:       relativeRootDir,
			Dir:        dirName,
			FolderIcon: FolderIcon,
			Write:      a.write,
			Admin:      a.admin,
			DropBox:    dropBox,
		},
	}
	if !a.expires.IsZero() {
		input.Config.Expires = a.expires.Format(time.RFC3339)
	}

	builder := strings.Builder{}
	if err := indexTemplate.Execute(&builder, input); err != nil {
		return fmt.Sprintf("%v\n", err)
	}
	return builder.String()
}
