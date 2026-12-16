"""image-published.sh tells a published tag, a missing tag and a registry failure apart."""
import os
import pathlib
import subprocess
import tempfile
import unittest

SCRIPT = pathlib.Path(__file__).resolve().parent.parent / "scripts" / "image-published.sh"


def run(docker_body, **env_extra):
    with tempfile.TemporaryDirectory() as tmp:
        docker = pathlib.Path(tmp) / "docker"
        docker.write_text("#!/bin/sh\n" + docker_body + "\n")
        docker.chmod(0o700)
        env = dict(os.environ, PATH=f"{tmp}:{os.environ['PATH']}", **env_extra)
        return subprocess.run(["bash", str(SCRIPT), "ghcr.io/example/portal:v2026.12.01"], env=env,
                              capture_output=True, text=True, check=False)


class ImagePublishedTest(unittest.TestCase):
    def test_published_tag(self):
        self.assertEqual(run('[ "$1 $2" = "manifest inspect" ] && echo "{}"').returncode, 0)

    def test_missing_tag(self):
        for message in ("no such manifest: ghcr.io/example/portal:v2026.12.01", "manifest unknown"):
            with self.subTest(message=message):
                self.assertEqual(run(f'echo "{message}" >&2; exit 1').returncode, 1)

    def test_registry_failure_is_not_a_missing_tag(self):
        result = run('echo "Get https://ghcr.io/v2/: net/http: TLS handshake timeout" >&2; exit 1')
        self.assertEqual(result.returncode, 2)
        self.assertIn("TLS handshake timeout", result.stderr)

    def test_denied_means_unpublished(self):
        # GHCR answers "denied" anonymously for a package that does not exist yet or is private.
        result = run('echo "Get \\"https://ghcr.io/v2/x/manifests/v1\\": denied" >&2; exit 1')
        self.assertEqual(result.returncode, 1)

    def test_authenticated_inspect_keeps_credentials(self):
        # The publish job asks whether a tag exists, so a private package must read as published.
        body = '[ "$DOCKER_CONFIG" = /ci/docker ] && echo "{}" || { echo "unauthorized" >&2; exit 1; }'
        self.assertEqual(run(body, DOCKER_CONFIG="/ci/docker", IMAGE_PUBLISHED_AUTH="1").returncode, 0)

    def test_authenticated_inspect_leaves_credentials_in_place(self):
        with tempfile.TemporaryDirectory() as cfg:
            pathlib.Path(cfg, "config.json").write_text("{}")
            run('echo "{}"', DOCKER_CONFIG=cfg, IMAGE_PUBLISHED_AUTH="1")
            self.assertTrue(pathlib.Path(cfg, "config.json").exists())

    def test_inspect_is_anonymous(self):
        self.assertEqual(run('[ -z "$(ls -A "$DOCKER_CONFIG")" ] && echo "{}"').returncode, 0)


if __name__ == "__main__":
    unittest.main()
