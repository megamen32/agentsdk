import base64
import json
import unittest
from service_client import decode_response, ServiceFailure
class TestService(unittest.TestCase):
    def fixture(self, **override):
        row={"version":1,"status":200,"content_type":"application/json","body":base64.b64encode(b'{"ok":true}').decode()}
        row.update(override)
        return json.dumps({"type":"text-delta","data":{"text":json.dumps(row)}}).encode()+b"\n"
    def test_success(self):
        self.assertEqual(decode_response(self.fixture()),(200,"application/json",b'{"ok":true}'))
    def test_error_or_missing(self):
        for raw in (b"",b'{"type":"error","data":{"error":"secret"}}\n',self.fixture()+self.fixture()):
            with self.assertRaises(ServiceFailure): decode_response(raw)
    def test_stream_incomplete(self):
        with self.assertRaises(ServiceFailure): decode_response(self.fixture(content_type="text/event-stream"))
    def test_invalid_type(self):
        with self.assertRaises(ServiceFailure): decode_response(self.fixture(content_type="text/html"))
if __name__=="__main__":unittest.main()
