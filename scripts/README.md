<!-- Generated from each script's first comment line and mise.toml's tasks. Edit those instead. -->

# Scripts

What each script in `scripts/` is for, read from its first comment line, and the mise tasks that run it. A test sits beside the script it tests, named `<subject>.test.<ext>`, and is listed with it.

## Top level

| Script        | Purpose                                                                                             | Tested by | mise task                   |
| ------------- | --------------------------------------------------------------------------------------------------- | --------- | --------------------------- |
| `mod-tidy.sh` | Tidies every module standalone.                                                                     |           | `init`                      |
| `modules.sh`  | Runs one check across every Go module: the root module, then each integration ecosystem.json lists. |           | `lint`, `test`, `vulncheck` |
| `release.sh`  | Releases every module at one version.                                                               |           | `release`                   |
