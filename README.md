# Agentic Crawler

Self-learning news article extractor. Uses a local LLM (via LM Studio)
to figure out each site's article container once, caches the CSS pattern
in ChromaDB, and reuses it for subsequent articles on the same domain —
zero LLM calls on cache hits. Patterns self-heal: if a site redesigns
and the cached pattern fails validation, the LLM re-learns it.

## Setup
pip install -r requirements.txt
# Start LM Studio, load a small non-reasoning instruct model
# (e.g. Qwen2.5-3B-Instruct), start the local server on :1234

## Usage
python agentic_crawler.py https://example.com/some-article
python agentic_crawler.py --list     # show learned patterns
python agentic_crawler.py --force <url>   # re-learn a domain
python agentic_crawler.py --flush    # wipe the database
