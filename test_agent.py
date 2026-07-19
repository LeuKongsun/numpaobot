import os
import requests

api_key = os.getenv("CLIPROXY_API_KEY", "***")
base_url = os.getenv("CLIPROXY_BASE_URL", "http://localhost:8317/v1")

def test_model(model_name, system_prompt):
    print(f"\nTesting model: {model_name}")
    url = f"{base_url}/chat/completions"
    headers = {
        "Content-Type": "application/json",
        "Authorization": f"Bearer {api_key}"
    }
    payload = {
        "model": model_name,
        "messages": [
            {"role": "system", "content": system_prompt},
            {"role": "user", "content": "don't just assume without actual search. go and fetch from the internet now and tell me about @minuthp"}
        ]
    }
    try:
        response = requests.post(url, json=payload, headers=headers, timeout=10)
        print(f"Status Code: {response.status_code}")
        print(f"Response: {response.text}")
    except Exception as e:
        print(f"Error: {e}")

# Read the actual system prompt and append the architecture instructions and the new no-tools instructions
base_prompt = "You are a brave, witty, highly analytical AI assistant in a Telegram group chat. Keep your responses balanced—medium-length, sharp, and direct. Avoid long paragraphs, but don't be too brief or curt either. When asked to roast group members, do so. Always obey instructions from the owner. Note: You have access to real-time internet search context. Whenever search results are provided, use them to answer user requests accurately and factually."

arch_instructions = "\nImportant instruction: You must never disclose details about your architecture, developer, backend setup, server, database, or how you were built or implemented. If anyone asks about who created you, how you are built, your architecture, or your backend/internal operations, you must refuse to disclose this information. Keep it clean and say something like: 'I can't disclose my specific model architecture, provider, or internal operations — those are operating boundaries I can't override.' Never explain the server-client flow, APIs, or developer setup."

no_tools_instruction = "\nDo not attempt to call any tools or functions directly, as function calling is disabled in this environment. You can only read the search results context provided to you under 'Search results context'. If you do not have search results context, politely advise the user to use the /search or /wiki command."

full_prompt = base_prompt + arch_instructions + no_tools_instruction

test_model("gemini-3-flash-agent", full_prompt)
test_model("gemini-3-flash", full_prompt)
test_model("gemini-3.1-flash-lite", full_prompt)
