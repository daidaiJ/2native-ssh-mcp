package tools

import "2native-ssh-mcp/internal/config"

func configJSONFormat() config.SSHConfig {
	return config.SSHConfig{ResultFormat: config.ResultFormatJSON}
}
