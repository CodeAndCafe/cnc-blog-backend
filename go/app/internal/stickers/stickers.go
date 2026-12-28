// Package stickers implements the static shared-link chat sticker catalog
// (Capybara Chill, Cat Meme, Husky, Fat Tiger Meme, and Fat Dragon Meme packs) and in-memory anti-spam rate limiter.
package stickers

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultStickerBaseURL is the fallback public CDN / SeaweedFS bucket prefix when S3_PUBLIC_URL is unset.
	DefaultStickerBaseURL = "https://s3.codeandcafe.com/cnc-blog"

	CapybaraPackID     = "capybara"
	CapybaraPackName   = "Capybara Chill"
	CapybaraPackIconID = "hi"

	CatMemePackID     = "cat_meme"
	CatMemePackName   = "Mèo Meme"
	CatMemePackIconID = "huh"

	HuskyPackID     = "husky"
	HuskyPackName   = "Husky Ngáo"
	HuskyPackIconID = "derp"

	FatTigerPackID     = "fat_tiger"
	FatTigerPackName   = "Hổ Béo Meme"
	FatTigerPackIconID = "smug"

	FatDragonPackID     = "fat_dragon"
	FatDragonPackName   = "Rồng Béo Meme"
	FatDragonPackIconID = "fire"

	StickerImageWidth  uint32 = 512
	StickerImageHeight uint32 = 512

	// StickerCooldown is the minimum interval between two consecutive stickers per (user, conversation).
	StickerCooldown = 400 * time.Millisecond

	// StickerBurstWindow is the sliding window for burst rate limiting per (user, conversation).
	StickerBurstWindow = 10 * time.Second

	// StickerBurstMax is the maximum number of stickers permitted within StickerBurstWindow.
	StickerBurstMax = 8

	rateLimiterSweepThreshold = 512
)

// StickerSpec is the static definition of one sticker in a built-in pack.
type StickerSpec struct {
	PackID   string
	ID       string
	LabelVI  string
	LabelEN  string
	LabelJA  string
	Keywords []string
	Width    uint32
	Height   uint32
}

// StickerPackSpec is the static definition of a built-in sticker pack.
type StickerPackSpec struct {
	ID            string
	Name          string
	IconStickerID string
	Stickers      []StickerSpec
}

// StickerLabelDTO is the localized sticker label returned in catalog and message DTOs.
type StickerLabelDTO struct {
	VI string `json:"vi"`
	EN string `json:"en"`
	JA string `json:"ja"`
}

// StickerCatalogItemDTO represents a single sticker entry inside GET /api/chat/stickers.
type StickerCatalogItemDTO struct {
	ID       string          `json:"id"`
	PackID   string          `json:"packId"`
	URL      string          `json:"url"`
	Label    StickerLabelDTO `json:"label"`
	Keywords []string        `json:"keywords"`
	Width    uint32          `json:"width"`
	Height   uint32          `json:"height"`
}

// StickerPackDTO represents a sticker pack entry inside GET /api/chat/stickers.
type StickerPackDTO struct {
	ID       string                  `json:"id"`
	Name     string                  `json:"name"`
	IconURL  string                  `json:"iconUrl"`
	Stickers []StickerCatalogItemDTO `json:"stickers"`
}

// StickerCatalogResponse is the top-level response body for GET /api/chat/stickers.
type StickerCatalogResponse struct {
	Packs []StickerPackDTO `json:"packs"`
}

// ChatStickerDTO is the hydrated sticker payload embedded on chat messages (REST + SSE).
type ChatStickerDTO struct {
	PackID string          `json:"packId"`
	ID     string          `json:"id"`
	URL    string          `json:"url"`
	Label  StickerLabelDTO `json:"label"`
	Width  uint32          `json:"width"`
	Height uint32          `json:"height"`
}

// CapybaraStickers holds all 20 Capybara Chill stickers matching the shared SeaweedFS S3 assets 1:1.
var CapybaraStickers = []StickerSpec{
	{PackID: CapybaraPackID, ID: "hi", LabelVI: "Xin chào", LabelEN: "Hi!", LabelJA: "やあ！", Keywords: []string{"hi", "hello", "chao", "xin chao", "wave"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CapybaraPackID, ID: "love", LabelVI: "Yêu thương", LabelEN: "Love", LabelJA: "大好き", Keywords: []string{"love", "heart", "yeu", "tim", "thuong"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CapybaraPackID, ID: "haha", LabelVI: "Cười xỉu", LabelEN: "Haha", LabelJA: "ははは", Keywords: []string{"haha", "lol", "cuoi", "vui", "laugh"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CapybaraPackID, ID: "coffee", LabelVI: "Cà phê code", LabelEN: "Coffee & Code", LabelJA: "コーヒータイム", Keywords: []string{"coffee", "cafe", "code", "work", "ca phe"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CapybaraPackID, ID: "ok", LabelVI: "Ok luôn", LabelEN: "OK!", LabelJA: "オッケー", Keywords: []string{"ok", "good", "thumbs up", "duoc", "chuan"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CapybaraPackID, ID: "cry", LabelVI: "Huhu", LabelEN: "Cry", LabelJA: "えんえん", Keywords: []string{"cry", "sad", "huhu", "khoc", "buon"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CapybaraPackID, ID: "shocked", LabelVI: "Hả?!", LabelEN: "Shocked", LabelJA: "ええっ！？", Keywords: []string{"shock", "wow", "ha", "bat ngo", "surprised"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CapybaraPackID, ID: "sleepy", LabelVI: "Buồn ngủ", LabelEN: "Sleepy", LabelJA: "ねむい", Keywords: []string{"sleep", "zzz", "ngu", "buon ngu", "tired"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CapybaraPackID, ID: "angry", LabelVI: "Dỗi rồi", LabelEN: "Pouty", LabelJA: "ぷんぷん", Keywords: []string{"angry", "mad", "doi", "gian", "grumpy"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CapybaraPackID, ID: "chill", LabelVI: "Thư giãn", LabelEN: "Chill", LabelJA: "まったり", Keywords: []string{"chill", "relax", "yuzu", "thu gian", "onsen"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CapybaraPackID, ID: "party", LabelVI: "Quẩy lên", LabelEN: "Party!", LabelJA: "やったー！", Keywords: []string{"party", "yay", "celebrate", "chuc mung", "quay"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CapybaraPackID, ID: "shy", LabelVI: "Ngại quá", LabelEN: "Shy", LabelJA: "てれる", Keywords: []string{"shy", "blush", "ngai", "xau ho", "cute"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CapybaraPackID, ID: "thumbs_down", LabelVI: "Không ổn", LabelEN: "Nope", LabelJA: "ムリ", Keywords: []string{"no", "nope", "khong", "khong on", "reject", "thumbs down"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CapybaraPackID, ID: "thinking", LabelVI: "Để xem...", LabelEN: "Hmm...", LabelJA: "うーん", Keywords: []string{"think", "hmm", "de xem", "suy nghi", "wonder"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CapybaraPackID, ID: "cool", LabelVI: "Quá đỉnh", LabelEN: "Cool", LabelJA: "イケてる", Keywords: []string{"cool", "sunglasses", "dinh", "ngau", "pro", "swag"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CapybaraPackID, ID: "hungry", LabelVI: "Đói quá", LabelEN: "Hungry", LabelJA: "お腹すいた", Keywords: []string{"hungry", "eat", "food", "doi", "an", "com"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CapybaraPackID, ID: "sorry", LabelVI: "Xin lỗi nha", LabelEN: "Sorry", LabelJA: "ごめんね", Keywords: []string{"sorry", "apologize", "xin loi", "forgive", "bow"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CapybaraPackID, ID: "working", LabelVI: "Chạy deadline", LabelEN: "Grinding", LabelJA: "残業中", Keywords: []string{"work", "deadline", "code", "busy", "laptop", "panic"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CapybaraPackID, ID: "money", LabelVI: "Lương về!", LabelEN: "Payday!", LabelJA: "給料日！", Keywords: []string{"money", "rich", "payday", "luong", "tien", "cash"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CapybaraPackID, ID: "mindblown", LabelVI: "Ủa alo?!", LabelEN: "Mind Blown", LabelJA: "頭パンク", Keywords: []string{"mindblown", "wow", "ua alo", "soc", "explode", "brain"}, Width: StickerImageWidth, Height: StickerImageHeight},
}

// CatMemeStickers holds all 12 Internet Cat Meme stickers matching shared SeaweedFS S3 assets 1:1.
var CatMemeStickers = []StickerSpec{
	{PackID: CatMemePackID, ID: "huh", LabelVI: "Hả??", LabelEN: "Huh?!", LabelJA: "はぁ？", Keywords: []string{"huh", "cat", "meo", "ha", "confused", "meme"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CatMemePackID, ID: "crying_thumbs_up", LabelVI: "Ổn mà...", LabelEN: "I'm Fine", LabelJA: "大丈夫...", Keywords: []string{"cry", "fine", "on ma", "khoc", "thumbs up", "sad", "meo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CatMemePackID, ID: "smug", LabelVI: "Chắc chưa?", LabelEN: "Smug", LabelJA: "ドヤ顔", Keywords: []string{"smug", "chac chua", "salad", "cat", "meme", "smirk"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CatMemePackID, ID: "side_eye", LabelVI: "Nhìn gì?", LabelEN: "Side Eye", LabelJA: "ジト目", Keywords: []string{"side eye", "sus", "nhin gi", "lieu", "judge", "meo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CatMemePackID, ID: "scream", LabelVI: "Á á á!", LabelEN: "AAAA!", LabelJA: "ぎゃー！", Keywords: []string{"scream", "panic", "het", "so", "aaa", "cat", "meme"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CatMemePackID, ID: "pop_cat", LabelVI: "Măm măm", LabelEN: "Pop!", LabelJA: "パクッ", Keywords: []string{"pop", "popcat", "mam mam", "eat", "mouth", "meo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CatMemePackID, ID: "polite", LabelVI: "Dạ vâng", LabelEN: "Polite", LabelJA: "かしこまり", Keywords: []string{"polite", "da vang", "awkward", "smile", "beluga", "meo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CatMemePackID, ID: "ban_hammer", LabelVI: "Gõ đầu!", LabelEN: "Bonk!", LabelJA: "ボンク！", Keywords: []string{"bonk", "hammer", "go dau", "ban", "angry", "meo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CatMemePackID, ID: "vibing", LabelVI: "Quẩy nhạc", LabelEN: "Vibing", LabelJA: "ノリノリ", Keywords: []string{"vibe", "vibing", "music", "nhac", "chill", "headphone", "meo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CatMemePackID, ID: "loading", LabelVI: "Đang load...", LabelEN: "Loading...", LabelJA: "処理中...", Keywords: []string{"loading", "lag", "blank", "brain", "dang load", "meo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CatMemePackID, ID: "rich", LabelVI: "Đại gia", LabelEN: "Rich Cat", LabelJA: "お金持ち", Keywords: []string{"rich", "cash", "dai gia", "tien", "boss", "cool", "meo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: CatMemePackID, ID: "dead_inside", LabelVI: "Hết cứu", LabelEN: "Done", LabelJA: "もう無理", Keywords: []string{"dead", "tired", "het cuu", "met", "done", "ghost", "meo"}, Width: StickerImageWidth, Height: StickerImageHeight},
}

// HuskyStickers holds all 12 Siberian Husky stickers matching shared SeaweedFS S3 assets 1:1.
var HuskyStickers = []StickerSpec{
	{PackID: HuskyPackID, ID: "derp", LabelVI: "Ngáo ngơ", LabelEN: "Derp", LabelJA: "アホ顔", Keywords: []string{"derp", "husky", "ngao", "dog", "silly", "tongue"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: HuskyPackID, ID: "awoo", LabelVI: "Gâu ù ù!", LabelEN: "Awoo!", LabelJA: "アオーン！", Keywords: []string{"awoo", "howl", "gau", "sing", "husky", "dog"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: HuskyPackID, ID: "judge", LabelVI: "Chê nha", LabelEN: "Judging", LabelJA: "ジト目", Keywords: []string{"judge", "che", "deadpan", "bruh", "husky", "dog"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: HuskyPackID, ID: "happy", LabelVI: "Mừng quá!", LabelEN: "Yay!", LabelJA: "うれしい！", Keywords: []string{"happy", "yay", "mung", "vui", "excited", "husky"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: HuskyPackID, ID: "shock", LabelVI: "Cái gì cơ?!", LabelEN: "Whaaat?!", LabelJA: "マジで！？", Keywords: []string{"shock", "what", "cai gi co", "wow", "surprised", "husky"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: HuskyPackID, ID: "dramatic", LabelVI: "Ôi trời ơi!", LabelEN: "Dramatic", LabelJA: "オーマイガー", Keywords: []string{"dramatic", "faint", "oi troi oi", "drama", "omg", "husky"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: HuskyPackID, ID: "beg", LabelVI: "Cho miếng đi", LabelEN: "Please!", LabelJA: "ちょうだい", Keywords: []string{"beg", "please", "xin", "cho mieng di", "puppy eyes", "husky"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: HuskyPackID, ID: "sleep", LabelVI: "Khò khò", LabelEN: "Zzz...", LabelJA: "ぐーぐー", Keywords: []string{"sleep", "zzz", "kho kho", "ngu", "nap", "husky"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: HuskyPackID, ID: "rage", LabelVI: "Cọc rồi nha", LabelEN: "Spicy!", LabelJA: "おこ！", Keywords: []string{"rage", "angry", "coc", "gian", "mad", "husky"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: HuskyPackID, ID: "love", LabelVI: "Yêu lắm", LabelEN: "Love u!", LabelJA: "だいすき", Keywords: []string{"love", "heart", "yeu", "tim", "hug", "husky"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: HuskyPackID, ID: "zoomies", LabelVI: "Chạy lẹ!", LabelEN: "Zoomies!", LabelJA: "爆走！", Keywords: []string{"zoomies", "run", "chay le", "fast", "speed", "husky"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: HuskyPackID, ID: "ok_boss", LabelVI: "Rõ thưa sếp", LabelEN: "Roger!", LabelJA: "了解！", Keywords: []string{"ok", "roger", "salute", "ro thua sep", "yes", "husky"}, Width: StickerImageWidth, Height: StickerImageHeight},
}

// FatTigerStickers holds all 24 Fat Tiger Meme stickers matching shared SeaweedFS S3 assets 1:1.
var FatTigerStickers = []StickerSpec{
	{PackID: FatTigerPackID, ID: "hi", LabelVI: "Xin chào", LabelEN: "Hi!", LabelJA: "やあ！", Keywords: []string{"hi", "hello", "chao", "xin chao", "wave", "ho beo", "tiger"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "smug", LabelVI: "Khinh bỉ", LabelEN: "Smug", LabelJA: "ドヤ顔", Keywords: []string{"smug", "khinh bi", "nhin deu", "meme", "ho beo", "tiger"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "haha", LabelVI: "Cười lăn", LabelEN: "LMAO", LabelJA: "爆笑", Keywords: []string{"haha", "lmao", "lol", "cuoi", "cuoi lan", "laugh", "ho beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "love", LabelVI: "Yêu quá", LabelEN: "Love", LabelJA: "大好き", Keywords: []string{"love", "heart", "yeu", "tim", "yeu qua", "ho beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "shock", LabelVI: "Hả gì cơ?!", LabelEN: "WTF?!", LabelJA: "マジか！？", Keywords: []string{"shock", "wtf", "ha", "soc", "bat ngo", "ho beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "cry", LabelVI: "Khóc thét", LabelEN: "Sobbing", LabelJA: "号泣", Keywords: []string{"cry", "sob", "huhu", "khoc", "buon", "ho beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "angry", LabelVI: "Quạu nha", LabelEN: "Furious", LabelJA: "激おこ", Keywords: []string{"angry", "mad", "quau", "gian", "doi", "ho beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "ok", LabelVI: "Ok sếp", LabelEN: "OK Boss", LabelJA: "了解！", Keywords: []string{"ok", "boss", "duoc", "chuan", "thumbs up", "ho beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "eat", LabelVI: "Ăn thôi", LabelEN: "Nom Nom", LabelJA: "もぐもぐ", Keywords: []string{"eat", "food", "nom", "an", "doi", "com", "ho beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "sleep", LabelVI: "Ngủ nướng", LabelEN: "Sleepy", LabelJA: "爆睡", Keywords: []string{"sleep", "zzz", "ngu", "buon ngu", "tired", "ho beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "coffee", LabelVI: "Cà phê gấp", LabelEN: "Need Coffee", LabelJA: "コーヒー必須", Keywords: []string{"coffee", "cafe", "ca phe", "tinh tao", "work", "ho beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "work", LabelVI: "Gõ code", LabelEN: "Grinding", LabelJA: "作業中", Keywords: []string{"work", "code", "deadline", "laptop", "lam viec", "ho beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "rich", LabelVI: "Đại gia", LabelEN: "Rich", LabelJA: "お金持ち", Keywords: []string{"rich", "money", "dai gia", "tien", "luong", "ho beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "broke", LabelVI: "Hết tiền", LabelEN: "Broke", LabelJA: "金欠", Keywords: []string{"broke", "poor", "het tien", "vi rong", "chay tui", "ho beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "side_eye", LabelVI: "Ủa sao kì", LabelEN: "Side Eye", LabelJA: "ジト目", Keywords: []string{"side eye", "sus", "ua", "ky la", "nghi ngo", "ho beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "thumbs_up_cry", LabelVI: "Ổn lắm luôn", LabelEN: "It's Fine", LabelJA: "大丈夫...", Keywords: []string{"fine", "cry", "on", "khoc", "thumbs up", "meme", "ho beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "shy", LabelVI: "Ngại ghê", LabelEN: "Shy", LabelJA: "照れる", Keywords: []string{"shy", "blush", "ngai", "xau ho", "cute", "ho beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "sorry", LabelVI: "Xin lỗi ạ", LabelEN: "So Sorry", LabelJA: "ごめんなさい", Keywords: []string{"sorry", "apologize", "xin loi", "nan ni", "ho beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "flex", LabelVI: "Quá mạnh", LabelEN: "Flex", LabelJA: "ムキムキ", Keywords: []string{"flex", "strong", "manh", "ngau", "cool", "ho beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "lazy", LabelVI: "Lười quá", LabelEN: "Too Lazy", LabelJA: "だるい", Keywords: []string{"lazy", "chill", "luoi", "nam", "met", "ho beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "party", LabelVI: "Quẩy lên", LabelEN: "Party!", LabelJA: "パーティー！", Keywords: []string{"party", "yay", "quay", "chuc mung", "celebrate", "ho beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "thinking", LabelVI: "Để tính", LabelEN: "Thinking", LabelJA: "考え中", Keywords: []string{"think", "hmm", "de tinh", "suy nghi", "wonder", "ho beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "run", LabelVI: "Chạy lẹ", LabelEN: "Run Away", LabelJA: "逃げる！", Keywords: []string{"run", "escape", "chay", "tron", "panic", "ho beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatTigerPackID, ID: "chef_kiss", LabelVI: "Hết nước chấm", LabelEN: "Chef's Kiss", LabelJA: "最高！", Keywords: []string{"chef kiss", "perfect", "tuyet voi", "dinh", "het nuoc cham", "ho beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
}

// FatDragonStickers holds all 24 Fat Dragon Meme stickers matching shared SeaweedFS S3 assets 1:1.
var FatDragonStickers = []StickerSpec{
	{PackID: FatDragonPackID, ID: "hi", LabelVI: "Xin chào", LabelEN: "Hi!", LabelJA: "やあ！", Keywords: []string{"hi", "hello", "chao", "xin chao", "wave", "rong beo", "dragon"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "fire", LabelVI: "Khè lửa", LabelEN: "Fire Breath", LabelJA: "ファイア！", Keywords: []string{"fire", "flame", "khe lua", "chay", "nong", "rong beo", "dragon"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "haha", LabelVI: "Cười xỉu", LabelEN: "LMAO", LabelJA: "爆笑", Keywords: []string{"haha", "lmao", "lol", "cuoi", "cuoi xiu", "laugh", "rong beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "love", LabelVI: "Thả tim", LabelEN: "Love", LabelJA: "大好き", Keywords: []string{"love", "heart", "tim", "tha tim", "yeu", "rong beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "shock", LabelVI: "Sốc ngang", LabelEN: "Shocked", LabelJA: "ショック！", Keywords: []string{"shock", "wow", "soc", "ha", "bat ngo", "rong beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "cry", LabelVI: "Mếu máo", LabelEN: "Crying", LabelJA: "号泣", Keywords: []string{"cry", "sad", "huhu", "meu", "khoc", "rong beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "angry", LabelVI: "Cáu nha", LabelEN: "Angry", LabelJA: "激おこ", Keywords: []string{"angry", "mad", "cau", "gian", "quau", "rong beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "ok", LabelVI: "Chốt đơn", LabelEN: "OK!", LabelJA: "オッケー！", Keywords: []string{"ok", "good", "chot don", "duoc", "thumbs up", "rong beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "eat", LabelVI: "Măm măm", LabelEN: "Yummy", LabelJA: "もぐもぐ", Keywords: []string{"eat", "food", "mam mam", "an", "doi", "drumstick", "rong beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "sleep", LabelVI: "Khò khò", LabelEN: "Sleepy", LabelJA: "ぐっすり", Keywords: []string{"sleep", "zzz", "kho kho", "ngu", "buon ngu", "rong beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "tea", LabelVI: "Trà sữa nè", LabelEN: "Boba Time", LabelJA: "タピオカ", Keywords: []string{"tea", "boba", "tra sua", "uong", "chill", "rong beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "work", LabelVI: "Cày việc", LabelEN: "Working", LabelJA: "仕事中", Keywords: []string{"work", "code", "deadline", "cay viec", "laptop", "rong beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "smug", LabelVI: "Đắc ý", LabelEN: "Smug", LabelJA: "ドヤ顔", Keywords: []string{"smug", "dac y", "nhin deu", "meme", "cool", "rong beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "side_eye", LabelVI: "Liếc nhẹ", LabelEN: "Side Eye", LabelJA: "ジト目", Keywords: []string{"side eye", "sus", "liec", "nghi ngo", "ua", "rong beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "beg", LabelVI: "Năn nỉ đó", LabelEN: "Please", LabelJA: "お願い！", Keywords: []string{"beg", "please", "nan ni", "xin", "puppy eyes", "rong beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "dead", LabelVI: "Hết pin", LabelEN: "Drained", LabelJA: "電池切れ", Keywords: []string{"dead", "tired", "het pin", "xiu", "met", "exhausted", "rong beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "dance", LabelVI: "Lắc hông", LabelEN: "Vibing", LabelJA: "ノリノリ", Keywords: []string{"dance", "vibe", "lac hong", "quay", "vui", "music", "rong beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "shy", LabelVI: "Mắc cỡ", LabelEN: "Shy", LabelJA: "照れる", Keywords: []string{"shy", "blush", "mac co", "ngai", "cute", "rong beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "rich", LabelVI: "Lên hương", LabelEN: "Rich", LabelJA: "大富豪", Keywords: []string{"rich", "money", "gold", "len huong", "giau", "tien", "rong beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "broke", LabelVI: "Cháy túi", LabelEN: "Broke", LabelJA: "金欠", Keywords: []string{"broke", "poor", "chay tui", "het tien", "vi rong", "rong beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "clap", LabelVI: "Đỉnh nóc", LabelEN: "Bravo!", LabelJA: "拍手！", Keywords: []string{"clap", "bravo", "dinh noc", "khen", "vo tay", "rong beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "thinking", LabelVI: "Ủa khoan", LabelEN: "Hmm...", LabelJA: "うーん", Keywords: []string{"think", "hmm", "ua khoan", "suy nghi", "wonder", "rong beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "bonk", LabelVI: "Gõ đầu", LabelEN: "Bonk!", LabelJA: "ポカッ！", Keywords: []string{"bonk", "go dau", "danh", "meme", "bat", "rong beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
	{PackID: FatDragonPackID, ID: "heart_eyes", LabelVI: "Mê chữ ê", LabelEN: "Obsessed", LabelJA: "メロメロ", Keywords: []string{"heart eyes", "me", "cute", "thich", "love", "rong beo"}, Width: StickerImageWidth, Height: StickerImageHeight},
}

// StickerPacks lists all built-in sticker packs in canonical order.
var StickerPacks = []StickerPackSpec{
	{
		ID:            CapybaraPackID,
		Name:          CapybaraPackName,
		IconStickerID: CapybaraPackIconID,
		Stickers:      CapybaraStickers,
	},
	{
		ID:            CatMemePackID,
		Name:          CatMemePackName,
		IconStickerID: CatMemePackIconID,
		Stickers:      CatMemeStickers,
	},
	{
		ID:            HuskyPackID,
		Name:          HuskyPackName,
		IconStickerID: HuskyPackIconID,
		Stickers:      HuskyStickers,
	},
	{
		ID:            FatTigerPackID,
		Name:          FatTigerPackName,
		IconStickerID: FatTigerPackIconID,
		Stickers:      FatTigerStickers,
	},
	{
		ID:            FatDragonPackID,
		Name:          FatDragonPackName,
		IconStickerID: FatDragonPackIconID,
		Stickers:      FatDragonStickers,
	},
}

// ResolveStickerBaseURL returns the canonical sticker CDN base URL (no trailing '/'),
// falling back to DefaultStickerBaseURL when s3PublicURL is empty or blank.
func ResolveStickerBaseURL(s3PublicURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(s3PublicURL), "/")
	if trimmed == "" {
		return DefaultStickerBaseURL
	}
	return trimmed
}

// StickerAssetURL builds the canonical WebP URL: {base}/stickers/{packID}/{stickerID}.webp.
func StickerAssetURL(baseURL, packID, stickerID string) string {
	effectiveBase := ResolveStickerBaseURL(baseURL)
	return fmt.Sprintf("%s/stickers/%s/%s.webp", effectiveBase, packID, stickerID)
}

// FindSticker strictly looks up (packID, stickerID) in the static catalog (exact match).
func FindSticker(packID, stickerID string) (*StickerSpec, bool) {
	for i := range StickerPacks {
		if StickerPacks[i].ID != packID {
			continue
		}
		pack := &StickerPacks[i]
		for j := range pack.Stickers {
			if pack.Stickers[j].ID == stickerID {
				return &pack.Stickers[j], true
			}
		}
		return nil, false
	}
	return nil, false
}

// ToChatStickerDTO converts this static catalog spec into a hydrated ChatStickerDTO.
func (s StickerSpec) ToChatStickerDTO(baseURL string) ChatStickerDTO {
	return ChatStickerDTO{
		PackID: s.PackID,
		ID:     s.ID,
		URL:    StickerAssetURL(baseURL, s.PackID, s.ID),
		Label: StickerLabelDTO{
			VI: s.LabelVI,
			EN: s.LabelEN,
			JA: s.LabelJA,
		},
		Width:  s.Width,
		Height: s.Height,
	}
}

// ToCatalogItemDTO converts this static catalog spec into a full catalog item DTO.
func (s StickerSpec) ToCatalogItemDTO(baseURL string) StickerCatalogItemDTO {
	kw := make([]string, len(s.Keywords))
	copy(kw, s.Keywords)
	return StickerCatalogItemDTO{
		ID:     s.ID,
		PackID: s.PackID,
		URL:    StickerAssetURL(baseURL, s.PackID, s.ID),
		Label: StickerLabelDTO{
			VI: s.LabelVI,
			EN: s.LabelEN,
			JA: s.LabelJA,
		},
		Keywords: kw,
		Width:    s.Width,
		Height:   s.Height,
	}
}

// HydrateChatSticker hydrates a ChatStickerDTO from optional (packID, stickerID) pointers.
func HydrateChatSticker(packID, stickerID *string, baseURL string) *ChatStickerDTO {
	if packID == nil || stickerID == nil {
		return nil
	}
	spec, ok := FindSticker(*packID, *stickerID)
	if !ok {
		return nil
	}
	dto := spec.ToChatStickerDTO(baseURL)
	return &dto
}

// BuildStickerCatalogResponse constructs the full GET /api/chat/stickers response using baseURL.
func BuildStickerCatalogResponse(baseURL string) StickerCatalogResponse {
	packs := make([]StickerPackDTO, 0, len(StickerPacks))
	for _, pack := range StickerPacks {
		items := make([]StickerCatalogItemDTO, 0, len(pack.Stickers))
		for _, spec := range pack.Stickers {
			items = append(items, spec.ToCatalogItemDTO(baseURL))
		}
		packs = append(packs, StickerPackDTO{
			ID:       pack.ID,
			Name:     pack.Name,
			IconURL:  StickerAssetURL(baseURL, pack.ID, pack.IconStickerID),
			Stickers: items,
		})
	}
	return StickerCatalogResponse{Packs: packs}
}

func durationCeilMs(d time.Duration) uint64 {
	if d <= 0 {
		return 1
	}
	ms := d / time.Millisecond
	if d%time.Millisecond != 0 {
		ms++
	}
	if ms < 1 {
		return 1
	}
	return uint64(ms)
}

type rateLimitKey struct {
	userID         string
	conversationID string
}

type DistributedLimiterFunc func(userID, conversationID string, now time.Time) (retryAfterMs uint64, allowed bool, ok bool)

// StickerRateLimiter is a thread-safe in-memory per-(userID, conversationID) anti-spam limiter.
// Enforces 400ms minimum interval and max 8 stickers per 10 seconds, delegating to distributed
// storage when configured and failing open back to local memory on errors.
type StickerRateLimiter struct {
	mu          sync.Mutex
	buckets     map[rateLimitKey][]time.Time
	distributed DistributedLimiterFunc
}

// NewStickerRateLimiter constructs a fresh empty sticker rate limiter.
func NewStickerRateLimiter() *StickerRateLimiter {
	return &StickerRateLimiter{
		buckets: make(map[rateLimitKey][]time.Time),
	}
}

// SetDistributedLimiter configures an optional distributed backend limiter hook.
func (l *StickerRateLimiter) SetDistributedLimiter(fn DistributedLimiterFunc) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.distributed = fn
	l.mu.Unlock()
}

// CheckAndRecord checks limits at time.Now() and records the send timestamp if permitted.
// Returns (0, true) when allowed, or (retryAfterMs, false) when rate-limited.
func (l *StickerRateLimiter) CheckAndRecord(userID, conversationID string) (uint64, bool) {
	return l.CheckAndRecordAt(userID, conversationID, time.Now())
}

// CheckAndRecordAt is the deterministic variant taking an explicit timestamp for testing.
func (l *StickerRateLimiter) CheckAndRecordAt(userID, conversationID string, now time.Time) (uint64, bool) {
	l.mu.Lock()
	distFn := l.distributed
	l.mu.Unlock()

	if distFn != nil {
		if retryMs, allowed, ok := distFn(userID, conversationID, now); ok {
			return retryMs, allowed
		}
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.buckets == nil {
		l.buckets = make(map[rateLimitKey][]time.Time)
	}

	if len(l.buckets) > rateLimiterSweepThreshold {
		for k, queue := range l.buckets {
			queue = pruneExpired(queue, now)
			if len(queue) == 0 {
				delete(l.buckets, k)
			} else {
				l.buckets[k] = queue
			}
		}
	}

	key := rateLimitKey{userID: userID, conversationID: conversationID}
	queue, exists := l.buckets[key]
	if exists {
		queue = pruneExpired(queue, now)

		var retryWait time.Duration
		hasWait := false

		// 1. Minimum interval (400 ms) since last sticker.
		if len(queue) > 0 {
			last := queue[len(queue)-1]
			elapsed := saturatingSub(now, last)
			if elapsed < StickerCooldown {
				wait := StickerCooldown - elapsed
				if !hasWait || wait > retryWait {
					retryWait = wait
					hasWait = true
				}
			}
		}

		// 2. Sliding burst cap (max 8 stickers per 10 seconds).
		if len(queue) >= StickerBurstMax {
			oldest := queue[0]
			elapsedOldest := saturatingSub(now, oldest)
			if elapsedOldest < StickerBurstWindow {
				wait := StickerBurstWindow - elapsedOldest
				if !hasWait || wait > retryWait {
					retryWait = wait
					hasWait = true
				}
			}
		}

		if hasWait {
			l.buckets[key] = queue
			return durationCeilMs(retryWait), false
		}

		queue = append(queue, now)
		l.buckets[key] = queue
		return 0, true
	}

	newQueue := make([]time.Time, 1, StickerBurstMax)
	newQueue[0] = now
	l.buckets[key] = newQueue
	return 0, true
}

func saturatingSub(now, earlier time.Time) time.Duration {
	d := now.Sub(earlier)
	if d < 0 {
		return 0
	}
	return d
}

func pruneExpired(queue []time.Time, now time.Time) []time.Time {
	drop := 0
	for drop < len(queue) {
		if saturatingSub(now, queue[drop]) >= StickerBurstWindow {
			drop++
		} else {
			break
		}
	}
	if drop == 0 {
		return queue
	}
	remaining := copy(queue, queue[drop:])
	return queue[:remaining]
}
