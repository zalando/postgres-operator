import subprocess
import unittest
from types import SimpleNamespace
from unittest.mock import Mock

from tests.k8s_api import K8s


class OperatorStatusDiagnosticsTest(unittest.TestCase):
    def setUp(self):
        self.k8s = K8s.__new__(K8s)
        self.k8s.get_operator_pod = Mock()
        self.k8s.exec_with_kubectl = Mock()

    def test_missing_operator_pod_is_recorded(self):
        self.k8s.get_operator_pod.return_value = None
        self.assertIsNone(self.k8s.get_operator_state())
        self.assertEqual(self.k8s.last_operator_state_observation, "no running operator pod")

    def test_failed_status_request_is_recorded(self):
        self.k8s.get_operator_pod.return_value = SimpleNamespace(metadata=SimpleNamespace(name="operator-1"))
        self.k8s.exec_with_kubectl.return_value = subprocess.CompletedProcess(
            [], 7, stdout=b"unavailable", stderr=b"connection refused"
        )
        self.assertIsNone(self.k8s.get_operator_state())
        self.assertIn("pod=operator-1, exit_code=7", self.k8s.last_operator_state_observation)
        self.assertIn("unavailable", self.k8s.last_operator_state_observation)
        self.assertIn("connection refused", self.k8s.last_operator_state_observation)

    def test_successful_status_request_is_recorded(self):
        self.k8s.get_operator_pod.return_value = SimpleNamespace(metadata=SimpleNamespace(name="operator-1"))
        self.k8s.exec_with_kubectl.return_value = subprocess.CompletedProcess(
            [], 0, stdout=b'{"0":"idle"}', stderr=b""
        )
        self.assertEqual(self.k8s.get_operator_state(), {"0": "idle"})
        self.assertIn('{"0":"idle"}', self.k8s.last_operator_state_observation)
