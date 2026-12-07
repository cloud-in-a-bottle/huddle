from collections.abc import Iterator
from typing import Any

import pytest
from openhost_test_harness import OpenhostStack


@pytest.fixture(scope="session")
def stack() -> Iterator[OpenhostStack]:
    """Build the Dockerfile, run the app under podman per cloudinabottle.toml, and front it with the real router.

    - stack.url                    through the router; owner-only paths need stack.owner_session
    - stack.app_url                direct to the container
    """
    with OpenhostStack() as s:
        yield s


@pytest.fixture(scope="session")
def browser_type_launch_args(browser_type_launch_args: dict[str, Any]) -> dict[str, Any]:
    """Give chromium a synthetic camera and microphone, and grant them without a prompt."""
    return {
        **browser_type_launch_args,
        "args": [
            "--use-fake-ui-for-media-stream",
            "--use-fake-device-for-media-stream",
            "--autoplay-policy=no-user-gesture-required",
        ],
    }
