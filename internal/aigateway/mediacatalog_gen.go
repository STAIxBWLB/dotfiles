package aigateway

// Code generated from the OmniRoute 3.8.55 npm package; DO NOT EDIT by hand.
// Regenerate on a pin change from the release's provider registries.

// mediaCatalogRelease is the release mediaCatalogProviders was taken from.
const mediaCatalogRelease = "3.8.55"

// mediaCatalogProviders lists every provider id and alias that has a
// non-chat catalog in OmniRoute 3.8.55, the providers whose models
// endpointCapabilities.ts isMediaOnlyTarget and webEndpointSupport can drop
// from chat: open-sse/config/videoRegistry.ts VIDEO_PROVIDERS,
// musicRegistry.ts MUSIC_PROVIDERS, ocrRegistry.ts OCR_PROVIDERS,
// audioRegistry.ts AUDIO_TRANSCRIPTION_PROVIDERS, AUDIO_TRANSLATION_PROVIDERS
// and AUDIO_SPEECH_PROVIDERS, imageRegistryData.ts IMAGE_PROVIDERS and
// XAI_SUBSCRIPTION_IMAGE_PROVIDERS (keys and alias fields),
// searchRegistry.ts SEARCH_PROVIDERS and webFetchProviders.ts
// WEB_FETCH_PROVIDERS. Only provider ids are carried, never model lists.
var mediaCatalogProviders = map[string]bool{
	"adobe-firefly": true, "agnes": true, "aihorde": true, "aimlapi": true,
	"ali": true, "alibaba": true, "antigravity": true, "anysearch-search": true,
	"assemblyai": true, "aws-polly": true, "azure-document-intelligence": true,
	"bailian-coding-plan": true, "bcp": true, "black-forest-labs": true, "brave-search": true,
	"cartesia": true, "cf": true, "cheaperinference": true, "cloudflare-ai": true,
	"codex": true, "codex-search": true, "cohere": true, "comfyui": true, "context7": true,
	"copilot-m365-web": true, "coqui": true, "cu": true, "cursor": true, "deapi": true,
	"deepgram": true, "deepinfra": true, "digitalocean": true, "duckduckgo-free": true,
	"elevenlabs": true, "exa-search": true, "fal-ai": true, "firecrawl": true,
	"firefly": true, "fireworks": true, "fishaudio": true, "flow": true, "gc": true,
	"gemini": true, "gladia": true, "google": true, "google-pse-search": true,
	"googleflow": true, "grok-cli": true, "groq": true, "gtts": true, "haiper": true,
	"hcnsec": true, "huggingface": true, "hyperbolic": true, "ideogram": true,
	"inworld": true, "jina-reader": true, "jina-search": true, "keenable-search": true,
	"kie": true, "kimi-search": true, "leonardo": true, "linkup-search": true,
	"lma": true, "lmarena": true, "magnific": true, "maxai": true, "minimax": true,
	"minimax-cn": true, "mistral": true, "muse-code": true, "mx": true, "nan": true,
	"nanobanana": true, "nanogpt": true, "nebius": true, "nimble-search": true,
	"novita": true, "nvidia": true, "ollama-search": true, "openai": true, "openrouter": true,
	"parallel-search": true, "perplexity-search": true, "playht": true, "pol": true,
	"pollinations": true, "qct": true, "qoder": true, "qwc": true, "qwen": true,
	"qwen-cloud": true, "qwen-cloud-token-plan": true, "recraft": true, "renderhour": true,
	"replicate": true, "rev-ai": true, "runwayml": true, "sdwebui": true, "searchapi-search": true,
	"searxng-search": true, "segmind": true, "sensenova": true, "serper-search": true,
	"soniox": true, "speechmatics": true, "stability-ai": true, "stx": true,
	"syntx": true, "tavily-search": true, "tinyfish": true, "together": true,
	"topaz": true, "tortoise": true, "uc": true, "udio": true, "vag": true,
	"veo-free": true, "veoaifree-web": true, "vercel-ai-gateway": true, "vertex": true,
	"vertex-deepseek-ocr": true, "x-search": true, "xai": true, "xai-oauth": true,
	"xao": true, "xiaomi-mimo": true, "xquik-search": true, "youcom-search": true,
	"zai-search": true, "zenmux": true,
}
