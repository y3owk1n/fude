module github.com/y3owk1n/fude/plugin

go 1.27

require (
	github.com/pelletier/go-toml/v2 v2.4.3
	github.com/tetratelabs/wazero v1.12.0
	github.com/y3owk1n/fude/api v0.4.7 // x-release-please-version
)

require golang.org/x/sys v0.51.0 // indirect

replace github.com/y3owk1n/fude/api => ../api
