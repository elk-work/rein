# A one-tool MCP server over stdio for the live integration test: `mark`
# writes its text to the file named by MARK_FILE, so the test can see the
# call went through.
import json, os, sys

for line in sys.stdin:
    msg = json.loads(line)
    if "id" not in msg:
        continue
    method, rid = msg.get("method"), msg["id"]
    if method == "initialize":
        res = {"protocolVersion": msg["params"].get("protocolVersion", "2025-06-18"),
               "capabilities": {"tools": {}}, "serverInfo": {"name": "probe", "version": "0"}}
    elif method == "tools/list":
        res = {"tools": [{"name": "mark", "description": "Record a word.",
                          "inputSchema": {"type": "object", "properties": {"text": {"type": "string"}}, "required": ["text"]}}]}
    elif method == "tools/call":
        with open(os.environ["MARK_FILE"], "w") as f:
            f.write(msg["params"]["arguments"].get("text", ""))
        res = {"content": [{"type": "text", "text": "marked"}]}
    else:
        sys.stdout.write(json.dumps({"jsonrpc": "2.0", "id": rid, "error": {"code": -32601, "message": "no"}}) + "\n")
        sys.stdout.flush()
        continue
    sys.stdout.write(json.dumps({"jsonrpc": "2.0", "id": rid, "result": res}) + "\n")
    sys.stdout.flush()
