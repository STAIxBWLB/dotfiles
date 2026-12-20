## dot ai mcp

Register and inspect amem, vmem and ares MCP integrations

### Synopsis

Register an installed family tool's MCP integration or inspect its health.

Install the tool with 'dot admit --class maintenance -- asuite install <id>'.
Registration uses the Copilot config when Copilot is selected. For Kiro,
preview agent-suite changes with 'asuite sync --hosts kiro', then run
'asuite sync --hosts kiro --apply'. Other agents still use the printed native
setup commands. No MCP service or LaunchAgent is started.
Memory audit/archive and legacy retirement stay under 'dot ai memory' and
'dot ai vault'.

```
dot ai mcp [flags]
```

### Examples

```
  dot ai mcp --help
```

### Options

```
  -h, --help[=true|false]   help for mcp
```

### Options inherited from parent commands

```
      --ascii[=true|false]     use ASCII markers regardless of locale
      --color string           color output: auto, always or never (default "auto")
      --config string          path to custom config YAML
      --dry-run[=true|false]   show what would be done without executing
      --home string            override home directory (for admin setup of other users)
      --verbose[=true|false]   show library and debug logs on stderr
      --yes[=true|false]       unattended mode (skip all prompts)
```

### SEE ALSO

* [dot ai](dot_ai.md)	 - AI CLI/config helpers and settings backup/restore
* [dot ai mcp install](dot_ai_mcp_install.md)	 - Register one installed family tool's MCP integration
* [dot ai mcp status](dot_ai_mcp_status.md)	 - Show one MCP integration's registration and version health

