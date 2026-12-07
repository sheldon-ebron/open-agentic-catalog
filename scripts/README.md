# Dependency maintenance scripts

These scripts update dependency manifests, lockfiles, and associated pins in the checkout. Run `make deps-update` from the repository root with the pinned tools. Set `DEPS` to a repository-relative project directory or `all`. Set `DAYS` to control the minimum age of newly selected releases. See the [dependency policy](../documentation/src/content/docs/reference/dependencies.md#update-dependencies-locally) for tool requirements, cutoff rules, and projects that require a separate update.

| File | Responsibility |
| --- | --- |
| [update-dependencies.py](update-dependencies.py) | Select tracked projects, run each resolver in a temporary working copy, and apply eligible changes. |
| [update_modules.py](update_modules.py) and [go_module_source.py](go_module_source.py) | Update Go and Cargo inputs and stage Go sources for module resolution. |
| [update_npm.py](update_npm.py) and [update_python.py](update_python.py) | Refresh npm manifests and locks, and Python project or requirements locks. |
| [update_peers.py](update_peers.py) | Refresh source provenance for the npm interoperability fixtures. |
| [update_common.py](update_common.py) | Define the hold outcome for updates that leave a project's inputs intact. |

Review the Git diff after an update. A held project keeps its current inputs, while other eligible projects can still change. Run the affected project's checks. When changing the updater, run its [resolver fixtures](../test/dependencies) from the root with `python3 -B -m unittest discover -s test/dependencies`.
