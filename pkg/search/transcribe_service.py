import sys
import os
import json
import logging
import urllib.request
import tempfile
from http.server import HTTPServer, BaseHTTPRequestHandler
import cgi

# Set up logging
logging.basicConfig(level=logging.INFO)

GEMINI_API_KEY = os.environ.get("GEMINI_API_KEY", "")
GEMINI_MODEL = "gemini-3.5-flash"

class TranscribeHandler(BaseHTTPRequestHandler):
    def do_POST(self):
        if self.path != '/transcribe':
            self.send_response(404)
            self.end_headers()
            return

        try:
            # Parse multipart form data
            form = cgi.FieldStorage(
                fp=self.rfile,
                headers=self.headers,
                environ={'REQUEST_METHOD': 'POST',
                         'CONTENT_TYPE': self.headers['Content-Type']}
            )
            
            if 'file' not in form:
                self.send_error_response(400, "Missing 'file' field in multipart form data")
                return

            file_item = form['file']
            if not file_item.file:
                self.send_error_response(400, "Empty file uploaded")
                return

            file_data = file_item.file.read()
            import base64
            base64_audio = base64.b64encode(file_data).decode('utf-8')
            
            # Determine mime type (default to audio/ogg for Telegram voice notes)
            mime_type = "audio/ogg"
            if file_item.filename:
                fn = file_item.filename.lower()
                if fn.endswith(".mp3"):
                    mime_type = "audio/mp3"
                elif fn.endswith(".wav"):
                    mime_type = "audio/wav"
                elif fn.endswith(".m4a"):
                    mime_type = "audio/m4a"

            logging.info(f"Transcribing audio with Gemini API ({GEMINI_MODEL})...")
            
            url = f"https://generativelanguage.googleapis.com/v1beta/models/{GEMINI_MODEL}:generateContent?key={GEMINI_API_KEY}"
            prompt_text = (
                "Listen closely to the audio. Transcribe the speech verbatim into the language being spoken. "
                "If the audio is in Khmer, transcribe strictly using standard Khmer script (អក្សរខ្មែរ). "
                "Do not summarize, do not translate to English, do not add notes, markdown code blocks, or extra text. "
                "Return ONLY the exact raw transcribed text."
            )
            
            payload = {
                "contents": [{
                    "parts": [
                        {
                            "text": prompt_text
                        },
                        {
                            "inline_data": {
                                "mime_type": mime_type,
                                "data": base64_audio
                            }
                        }
                    ]
                }],
                "generationConfig": {
                    "temperature": 0.0
                }
            }

            req = urllib.request.Request(
                url,
                data=json.dumps(payload).encode('utf-8'),
                headers={'Content-Type': 'application/json'}
            )

            with urllib.request.urlopen(req, timeout=30) as resp:
                res_json = json.loads(resp.read().decode('utf-8'))
                
            transcription = ""
            candidates = res_json.get("candidates", [])
            if candidates:
                parts = candidates[0].get("content", {}).get("parts", [])
                for part in parts:
                    if "text" in part:
                        transcription += part["text"]

            transcription = transcription.strip()
            logging.info(f"Transcription result: {transcription}")

            # Send success response
            self.send_response(200)
            self.send_header('Content-type', 'application/json')
            self.end_headers()
            
            response_data = {
                "text": transcription,
                "language": "km",
                "language_probability": 1.0
            }
            self.wfile.write(json.dumps(response_data).encode('utf-8'))

        except Exception as e:
            logging.error(f"Error processing transcription request: {e}")
            self.send_error_response(500, f"Internal server error: {str(e)}")

    def send_error_response(self, code, message):
        self.send_response(code)
        self.send_header('Content-type', 'application/json')
        self.end_headers()
        self.wfile.write(json.dumps({"error": message}).encode('utf-8'))

def run(server_class=HTTPServer, handler_class=TranscribeHandler, port=8318):
    server_address = ('127.0.0.1', port)
    httpd = server_class(server_address, handler_class)
    logging.info(f"Starting transcription server on port {port}...")
    httpd.serve_forever()

if __name__ == '__main__':
    run()
