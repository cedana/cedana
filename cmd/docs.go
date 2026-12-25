package cmd

// Hidden command that writes the parts of docs/ that say what the code already does: the CLI
// reference and its entries in SUMMARY.md, the settings and the feature matrix.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/keys"
	"github.com/cedana/cedana/pkg/plugins"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/jedib0t/go-pretty/v6/text"
	"github.com/spf13/cobra"
	"github.com/spf13/cobra/doc"
)

const (
	DOCS_DIR_CLI       = "docs/references/cli"
	DOCS_SUMMARY       = "docs/SUMMARY.md"
	DOCS_FEATURES      = "docs/get-started/features.md"
	DOCS_CONFIG        = "docs/get-started/configuration.md"
	DOCS_CONFIG_SOURCE = "pkg/config/types.go"
)

// Index page of the CLI reference, as the generated pages have none
const DOCS_CLI_README = `# CLI

Reference for the ` + "`cedana`" + ` CLI, generated from its help text. Start with [cedana](cedana.md).
`

var docGenCmd = &cobra.Command{
	Use:    "docs-gen",
	Hidden: true,
	Short:  "Generate the reference pages in docs/ (run by make docs-gen)",
	RunE: func(cmd *cobra.Command, args []string) error {
		// A plugin's commands and features are only known once it is loaded
		var missing []string
		for _, p := range plugins.Registry {
			if p.Type == plugins.SUPPORTED && plugins.Load()[p.Name] == nil {
				missing = append(missing, p.Name)
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("the docs cover every plugin, and %s could not be loaded from %s: run make docs-gen, which builds them",
				utils.StrList(missing), plugins.LibDir)
		}
		return errors.Join(cliDocs(), featureDocs(cmd.Context()), configDocs())
	},
}

func cliDocs() error {
	if err := os.RemoveAll(DOCS_DIR_CLI); err != nil {
		return err
	}
	if err := os.MkdirAll(DOCS_DIR_CLI, 0755); err != nil {
		return err
	}

	links := aliasedSubcommandLinks(rootCmd)
	linkHandler := func(file string) string {
		if target, ok := links[file]; ok {
			return target
		}
		return file
	}

	rootCmd.Long = strings.TrimSuffix(rootCmd.Long, "\n"+rootCmd.Version) // it changes with every commit
	if err := doc.GenMarkdownTreeCustom(rootCmd, DOCS_DIR_CLI, func(string) string { return "" }, linkHandler); err != nil {
		return err
	}

	pages, err := os.ReadDir(DOCS_DIR_CLI)
	if err != nil {
		return err
	}
	var commands []string
	for _, page := range pages {
		commands = append(commands, strings.ReplaceAll(strings.TrimSuffix(page.Name(), ".md"), "_", " "))
	}
	slices.Sort(commands)
	var entries strings.Builder
	for _, command := range commands {
		fmt.Fprintf(&entries, "  - [%s](references/cli/%s)\n", command, docFileName(command))
	}

	return errors.Join(
		os.WriteFile(filepath.Join(DOCS_DIR_CLI, "README.md"), []byte(DOCS_CLI_README), 0644),
		replaceInDoc(DOCS_SUMMARY, `(- \[CLI\]\(references/cli/README\.md\)\n)(  - .*\n)*`, entries.String()),
	)
}

// featureDocs puts what `cedana features` prints in the features page.
func featureDocs(ctx context.Context) error {
	text.DisableColors()
	var out bytes.Buffer
	pluginFeaturesCmd.SetOut(&out)
	pluginFeaturesCmd.SetContext(context.WithValue(ctx, keys.PLUGIN_MANAGER_CONTEXT_KEY, plugins.NewLocalManager()))
	if err := pluginFeaturesCmd.RunE(pluginFeaturesCmd, nil); err != nil {
		return err
	}
	matrix := regexp.MustCompile(`(?m) +$`).ReplaceAllString(out.String(), "")
	return replaceInDoc(DOCS_FEATURES, "(?s)(\n```\n).*?```\n", matrix+"```\n")
}

// configDocs puts a table for each section of the config in the configuration page, under its heading
// "Settings": the names and defaults from pkg/config, the meanings from the comments there.
func configDocs() error {
	file, err := parser.ParseFile(token.NewFileSet(), DOCS_CONFIG_SOURCE, nil, parser.ParseComments)
	if err != nil {
		return err
	}
	comments := map[string]string{} // by <struct>.<field>
	ast.Inspect(file, func(n ast.Node) bool {
		if spec, ok := n.(*ast.TypeSpec); ok {
			if fields, ok := spec.Type.(*ast.StructType); ok {
				for _, f := range fields.Fields.List {
					comments[spec.Name.Name+"."+f.Names[0].Name] = f.Doc.Text()
				}
			}
		}
		return true
	})

	const header = "| Setting | Default | Meaning |\n| --- | --- | --- |\n"
	var b strings.Builder
	b.WriteString("\n" + header)
	section := "Config"
	for _, field := range utils.ListLeaves(config.Config{}) {
		in, name, nested := strings.Cut(field, ".")
		if !nested {
			in, name = "Config", field
		}
		if in != section {
			section = in
			intro, err := meaning(in, comments["Config."+in])
			if err != nil {
				return err
			}
			fmt.Fprintf(&b, "\n## %s\n\n%s.\n\n%s", utils.GetTag(config.Config{}, in, config.FILE_TYPE), intro, header)
		}

		setting := utils.GetTag(config.Config{}, field, config.FILE_TYPE)
		names := []string{setting, config.EnvVar(setting)}
		if aliases := utils.GetTag(config.Config{}, field, "env_aliases"); aliases != "" {
			names = append(names, strings.Split(aliases, ",")...)
		}
		value := fmt.Sprint(utils.GetValue(config.Defaults, field))
		if value != "" {
			value = "`" + value + "`"
		}
		text, err := meaning(name, comments[in+"."+name])
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "| `%s` | %s | %s |\n", strings.Join(names, "`<br>`"), value, text)
	}
	return replaceInDoc(DOCS_CONFIG, `(?s)(\n## Settings\n).*`, b.String())
}

// meaning makes a field's comment a table's cell. It must begin with the field's name, which is left out.
func meaning(name, comment string) (string, error) {
	text, ok := strings.CutPrefix(comment, name+" ")
	if !ok {
		return "", fmt.Errorf("%s: the comment of %s must say what it is, beginning with its name", DOCS_CONFIG_SOURCE, name)
	}
	text = strings.TrimPrefix(strings.TrimPrefix(text, "is "), "are ")
	text = strings.ReplaceAll(strings.TrimSpace(text), "\n- ", "<br>- ")
	text = strings.ReplaceAll(strings.Join(strings.Fields(text), " "), "|", `\|`)
	if text = strings.TrimSuffix(text, "."); strings.Contains(text, ". ") {
		text += "."
	}
	return strings.ToUpper(text[:1]) + text[1:], nil
}

// replaceInDoc replaces what the pattern matches after its first group, which stays.
func replaceInDoc(path, pattern, with string) error {
	page, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	at := regexp.MustCompile(pattern).FindSubmatchIndex(page)
	if at == nil {
		return fmt.Errorf("%s has no place for what is generated: nothing matches %q", path, pattern)
	}
	return os.WriteFile(path, slices.Concat(page[:at[3]], []byte(with), page[at[1]:]), 0644)
}

// Subcommands of an alias (see utils.AliasOf) are shared with the aliased command, so their
// pages are generated under the aliased command's path. Maps the page file the alias links to,
// to the page that is actually generated.
func aliasedSubcommandLinks(cmd *cobra.Command) map[string]string {
	links := map[string]string{}
	for _, child := range cmd.Commands() {
		if child.Parent() != cmd {
			links[docFileName(cmd.CommandPath()+" "+child.Name())] = docFileName(child.CommandPath())
		}
		for k, v := range aliasedSubcommandLinks(child) {
			links[k] = v
		}
	}
	return links
}

func docFileName(commandPath string) string {
	return strings.ReplaceAll(commandPath, " ", "_") + ".md"
}
