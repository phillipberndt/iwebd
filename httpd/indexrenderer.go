package httpd

import (
	_ "embed"
	"fmt"
	"html/template"
	"net/url"
	"strings"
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
//	 "write": true}
type pageConfig struct {
	// URL of "/", relative to the page
	Root string `json:"root"`
	// The listed directory, relative to "/"
	Dir        string `json:"dir"`
	FolderIcon string `json:"folderIcon"`
	Write      bool   `json:"write"`
}

// Used for displaying a directory index.
func renderDirectoryIndexPage(a *access, dirName string, files []fileContentsFragment) string {
	type TemplateInputDirComponent struct {
		Link string
		Name string
	}
	type TemplateInput struct {
		Heading         string
		DirName         string
		DirLink         string
		RelativeRootDir string
		DirComponents   []TemplateInputDirComponent
		Files           []fileContentsFragment
		Write           bool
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
			name = "root"
		}
		components = append(components, TemplateInputDirComponent{Link: link, Name: name})
	}

	heading := "Directory Index for " + dirName

	input := TemplateInput{
		Heading:         heading,
		DirName:         dirName,
		DirLink:         link,
		RelativeRootDir: relativeRootDir,
		DirComponents:   components,
		Files:           files,
		Write:           a.write,
		Big:             a.write && len(files) == 0,
		Config: pageConfig{
			Root:       relativeRootDir,
			Dir:        dirName,
			FolderIcon: FolderIcon,
			Write:      a.write,
		},
	}

	builder := strings.Builder{}
	if err := indexTemplate.Execute(&builder, input); err != nil {
		return fmt.Sprintf("%v\n", err)
	}
	return builder.String()
}
