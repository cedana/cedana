package scripts

import _ "embed"

//go:embed install.sh
var Install string

//go:embed install-plugins.sh
var InstallPlugins string

//go:embed cleanup.sh
var Cleanup string

//go:embed uninstall.sh
var Uninstall string
