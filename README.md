# Agentic Crawler

Self-learning news article extractor. Uses a local LLM (via LM Studio)
to figure out each site's article container once, caches the CSS pattern
in ChromaDB, and reuses it for subsequent articles on the same domain —
zero LLM calls on cache hits. Patterns self-heal: if a site redesigns
and the cached pattern fails validation, the LLM re-learns it.

USE: %run search_agent.py "Balen Shah Saptari incident Sudan Gurung" --news --freshness w --max-results 10

## Setup
pip install -r requirements.txt
# Start LM Studio, load a small non-reasoning instruct model
# (e.g. Qwen2.5-3B-Instruct), start the local server on :1234
# Personally tested it on Qwen3.5 4B, you can try with smaller models
# The Logic is Very Simple. It looks for Scrapping Pattern Matching if it exists. 
# Uses it without using LLM
# If it Fails: Uses LLM to extract the Pattern.
# Uses the Pattern to Extract the Page.
# It works Universally. Since it does the pattern Matching in realtime.
# Since I'm from Nepal, I've tested it on Nepalese Newspapers. 

# I am Fully Aware of Clipping Issues(Generating Clipped News on some Sites)

## Usage
python agentic_crawler.py https://example.com/some-article
python agentic_crawler.py --list     # show learned patterns
python agentic_crawler.py --force <url>   # re-learn a domain
python agentic_crawler.py --flush    # wipe the database

if the site fights back use Scrapper_self_healing.ipynb and i'm using openthinker-agent-v1-sft in LM STUDIO
