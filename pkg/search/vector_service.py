import os
import json
import uvicorn
import numpy as np
import urllib.request
from fastapi import FastAPI, HTTPException
from pydantic import BaseModel
from turbovec import TurboQuantIndex

app = FastAPI(title="TurboVec Memory Microservice")

# Global variables
INDEX_FILE = "/home/kofra/app/telegram-bot/data/turbovec.idx"
DIMENSION = 3072
BIT_WIDTH = 4

# Initialize TurboVec Index
index = TurboQuantIndex(dim=DIMENSION, bit_width=BIT_WIDTH)
if os.path.exists(INDEX_FILE):
    try:
        index.load(INDEX_FILE)
        print(f"Loaded existing TurboVec index from {INDEX_FILE}")
    except Exception as e:
        print(f"Error loading index: {e}, creating a new one")
else:
    # Warm up / save initial empty index state
    os.makedirs(os.path.dirname(INDEX_FILE), exist_ok=True)
    index.write(INDEX_FILE)
    print(f"Created new empty TurboVec index at {INDEX_FILE}")

# We will keep a mapping of index_id to database row keys / document tags to resolve searches
MAPPING_FILE = "/home/kofra/app/telegram-bot/data/turbovec_mapping.json"
mapping = {}
if os.path.exists(MAPPING_FILE):
    try:
        with open(MAPPING_FILE, "r") as f:
            mapping = json.load(f)
        print("Loaded index mapping successfully")
    except Exception as e:
        print(f"Error loading mapping: {e}")

def save_state():
    try:
        index.write(INDEX_FILE)
        with open(MAPPING_FILE, "w") as f:
            json.dump(mapping, f)
    except Exception as e:
        print(f"Error saving state: {e}")

def get_embedding(text: str) -> list:
    """Retrieve text embedding from Google's Gemini-embedding API using GEMINI_API_KEY from .env"""
    api_key = os.getenv("GEMINI_API_KEY")
    if not api_key:
        # Check system .env fallback
        from dotenv import load_dotenv
        load_dotenv("/home/kofra/.hermes/.env")
        api_key = os.getenv("GEMINI_API_KEY")
        
    if not api_key:
        raise ValueError("GEMINI_API_KEY is not configured")

    url = f"https://generativelanguage.googleapis.com/v1beta/models/gemini-embedding-2:embedContent?key={api_key}"
    data = {
        "model": "models/gemini-embedding-2",
        "content": {"parts": [{"text": text}]}
    }
    
    req = urllib.request.Request(url, method="POST")
    req.add_header("Content-Type", "application/json")
    
    try:
        response = urllib.request.urlopen(req, data=json.dumps(data).encode("utf-8"), timeout=15)
        res = json.loads(response.read().decode("utf-8"))
        return res["embedding"]["values"]
    except Exception as e:
        raise RuntimeError(f"Gemini embedding API error: {e}")

class AddItemRequest(BaseModel):
    id: str # The SQLite row ID or unique tag string
    text: str # The raw text to embed and search

class QueryRequest(BaseModel):
    text: str # Query search string
    k: int = 5 # Number of nearest neighbors to return

@app.post("/add")
def add_item(item: AddItemRequest):
    try:
        emb = get_embedding(item.text)
        vector = np.array([emb]).astype("float32")
        
        # Add to index
        idx_pos = len(mapping)
        index.add(vector)
        
        # Update mapping pos to original ID
        mapping[str(idx_pos)] = item.id
        save_state()
        
        return {"status": "success", "index_position": idx_pos}
    except Exception as e:
        raise HTTPException(status_code=500, detail=str(e))

@app.post("/query")
def query_index(request: QueryRequest):
    try:
        if len(mapping) == 0:
            return {"results": []}
            
        emb = get_embedding(request.text)
        vector = np.array([emb]).astype("float32")
        
        # Query index
        scores, indices = index.search(vector, k=request.k)
        
        results = []
        # Flatten the arrays since search input was single batch
        scores = scores[0]
        indices = indices[0]
        
        for score, idx in zip(scores, indices):
            if str(idx) in mapping:
                results.append({
                    "id": mapping[str(idx)],
                    "score": float(score)
                })
        return {"results": results}
    except Exception as e:
        raise HTTPException(status_code=500, detail=str(e))

if __name__ == "__main__":
    uvicorn.run(app, host="127.0.0.1", port=8417)
