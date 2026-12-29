"""Check the app with the validators of the official Supervisor.

Run it in the image of the Supervisor, see test.sh. The Supervisor silently
drops a key it doesn't know, so this also checks that none is lost.
"""

from pathlib import Path
import sys

import yaml

from supervisor.apps.validate import SCHEMA_APP_CONFIG, SCHEMA_APP_TRANSLATIONS
from supervisor.store.validate import SCHEMA_REPOSITORY_CONFIG
from supervisor.utils.apparmor import validate_profile

root = Path(sys.argv[1])
folder = root / "lifeline"


def check(schema, file: Path) -> dict:
    given = yaml.safe_load(file.read_text())
    result = schema(yaml.safe_load(file.read_text()))
    lost = set(given) - set(result)
    assert not lost, f"{file.name}: the Supervisor does not know {lost}"
    return result


check(SCHEMA_REPOSITORY_CONFIG, root / "repository.yaml")
config = check(SCHEMA_APP_CONFIG, folder / "config.yaml")
options = set(config["schema"])
for language in ("en", "nl", "fr", "de"):
    texts = check(SCHEMA_APP_TRANSLATIONS, folder / "translations" / f"{language}.yaml")
    assert set(texts["configuration"]) == options, f"{language}: not the same options"
# Devices install what is here, and nothing but this check says that it is ours
assert config["image"] == "ghcr.io/powerlabs-be/power-pilot-lifeline", f"not our image: {config['image']}"
assert validate_profile(config["slug"], folder / "apparmor.txt")

for risky in ("host_network", "docker_api", "full_access", "homeassistant_api", "auth_api", "host_dbus", "host_pid"):
    assert not config[risky], f"{risky} is on"
assert not config.get("ports") and not config.get("privileged") and "homeassistant" not in config
print("The official Supervisor accepts the app")
