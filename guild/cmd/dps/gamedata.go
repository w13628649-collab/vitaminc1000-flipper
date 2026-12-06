package main

import (
	"bytes"
	"compress/gzip"
	"crypto/cipher"
	"crypto/des"
	_ "embed"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// 游戏静态数据:技能编号 → 技能名,怪物编号 → 怪物名 / 分类(Boss、精英……)。
//
// 两种编号都是游戏数据文件里按文档顺序排的下标,**每次游戏更新都可能整体错位**:拿 1.32.030
// 的技能表去对 1.32.040 的录包,弩、诅咒法杖、灵魂猎手各自对得上,换一段就全错了。所以启动时
// 直接从游戏安装目录读当前版本的 spells.bin / mobs.bin / localization.bin;读不到才用内嵌的
// 那份(`albion-dps -dump-gamedata cmd/dps/gamedata.json.gz` 从当前安装生成)。
//
//   - 技能:passivespell / activespell / togglespell 按文档顺序(注释掉的不算)
//   - 怪物:NewMob 事件的 key1 减 16 是 mobs 里 <Mob> 的下标(同 StatisticsAnalysis 的
//     InGameMobIndexOffset)
//
// .bin 是 DES-CBC 加密的 gzip XML,密钥是社区公开的(ao-data/ao-bin-dumps 的 BinaryDecrypter),
// 只用来读游戏自带的静态数据

//go:embed gamedata.json.gz
var gamedataGz []byte

var (
	binKey = []byte{48, 239, 114, 71, 66, 242, 4, 50}
	binIV  = []byte{14, 166, 220, 137, 219, 237, 220, 79}
)

const mobIndexOffset = 16

// MobDef 是一种怪
type MobDef struct {
	Unique   string `json:"u"`
	Name     string `json:"n"` // 中文名,没有为空
	Category string `json:"c"` // boss / miniboss / champion / trash / standard / summon ……
	Tier     int    `json:"t"`
}

// Boss:Boss 和小 Boss 都算,打它们的那场进「Boss 战」
func (m MobDef) Boss() bool { return m.Category == "boss" || m.Category == "miniboss" }

type gameData struct {
	Spells [][2]string `json:"spells"` // [唯一名, 中文名]
	Mobs   []MobDef    `json:"mobs"`
}

type gameTables struct {
	mu     sync.RWMutex
	d      gameData
	source string // 状态栏显示
}

var gd gameTables

func (t *gameTables) set(d gameData, source string) {
	t.mu.Lock()
	t.d, t.source = d, source
	t.mu.Unlock()
}

// loadEmbedded 装内嵌的兜底表
func (t *gameTables) loadEmbedded() {
	zr, err := gzip.NewReader(bytes.NewReader(gamedataGz))
	if err != nil {
		return
	}
	var d gameData
	if json.NewDecoder(zr).Decode(&d) == nil {
		t.set(d, fmt.Sprintf("内嵌表(技能 %d、怪物 %d,游戏更新后可能错位)", len(d.Spells), len(d.Mobs)))
	}
}

func (t *gameTables) Source() string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.source
}

// spellName 给界面显示的技能名:中文名,没有就唯一名;-1 是没带技能编号的(普攻)
func spellName(i int) string {
	gd.mu.RLock()
	defer gd.mu.RUnlock()
	switch {
	case i == -1:
		return "普通攻击"
	case i >= 0 && i < len(gd.d.Spells):
		if gd.d.Spells[i][1] != "" {
			return gd.d.Spells[i][1]
		}
		return gd.d.Spells[i][0]
	}
	return "技能 #" + strconv.Itoa(i)
}

// mobDef 按 NewMob 的 key1 查怪
func mobDef(index int) (MobDef, bool) {
	gd.mu.RLock()
	defer gd.mu.RUnlock()
	i := index - mobIndexOffset
	if i < 0 || i >= len(gd.d.Mobs) {
		return MobDef{}, false
	}
	return gd.d.Mobs[i], true
}

// loadGameData 从游戏安装目录(放 Albion-Online.exe 的那层)读当前版本的技能表和怪物表
func loadGameData(gameDir string) (gameData, error) {
	var d gameData
	data := filepath.Join(gameDir, "Albion-Online_Data", "StreamingAssets", "GameData")
	sx, err := readBin(filepath.Join(data, "spells.bin"))
	if err != nil {
		return d, err
	}
	spellList, need, err := parseSpells(sx)
	if err != nil {
		return d, err
	}
	mx, err := readBin(filepath.Join(data, "mobs.bin"))
	if err != nil {
		return d, err
	}
	mobs, mobTags, err := parseMobs(mx, need)
	if err != nil {
		return d, err
	}
	lx, err := readBin(filepath.Join(data, "localization.bin"))
	if err != nil {
		return d, err
	}
	zh, err := parseZH(lx, need)
	if err != nil {
		return d, err
	}
	d.Spells = make([][2]string, len(spellList))
	for i, s := range spellList {
		d.Spells[i] = [2]string{s.unique, zh[s.tag]}
	}
	for i := range mobs {
		mobs[i].Name = zh[mobTags[i]]
	}
	d.Mobs = mobs
	return d, nil
}

// readBin 解开游戏的 .bin:DES-CBC 解密、去 PKCS#7 填充、gunzip
func readBin(path string) ([]byte, error) {
	enc, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(enc) == 0 || len(enc)%des.BlockSize != 0 {
		return nil, fmt.Errorf("%s 长度 %d 不是 DES 块的整数倍", filepath.Base(path), len(enc))
	}
	blk, err := des.NewCipher(binKey)
	if err != nil {
		return nil, err
	}
	plain := make([]byte, len(enc))
	cipher.NewCBCDecrypter(blk, binIV).CryptBlocks(plain, enc)
	pad := int(plain[len(plain)-1])
	if pad < 1 || pad > des.BlockSize || pad > len(plain) {
		return nil, fmt.Errorf("%s 解密后填充不对,密钥可能换了", filepath.Base(path))
	}
	zr, err := gzip.NewReader(bytes.NewReader(plain[:len(plain)-pad]))
	if err != nil {
		return nil, fmt.Errorf("%s 解密后不是 gzip,密钥可能换了: %w", filepath.Base(path), err)
	}
	return io.ReadAll(zr)
}

type spellDef struct{ unique, tag string }

// parseSpells 按文档顺序列出全部技能(XML 解析器自然跳过注释掉的),need 里记下要查的本地化键
func parseSpells(x []byte) ([]spellDef, map[string]bool, error) {
	var list []spellDef
	need := map[string]bool{}
	err := eachStart(x, func(se xml.StartElement) {
		switch se.Name.Local {
		case "passivespell", "activespell", "togglespell":
		default:
			return
		}
		s := spellDef{unique: attr(se, "uniquename"), tag: attr(se, "namelocatag")}
		if s.tag == "" {
			s.tag = "@SPELLS_" + s.unique
		}
		need[s.tag] = true
		list = append(list, s)
	})
	if err == nil && len(list) == 0 {
		err = errors.New("spells 里一个技能都没有")
	}
	return list, need, err
}

// parseMobs 按文档顺序列出全部怪,返回每只怪的本地化键(同时记进 need)
func parseMobs(x []byte, need map[string]bool) ([]MobDef, []string, error) {
	var mobs []MobDef
	var tags []string
	err := eachStart(x, func(se xml.StartElement) {
		if se.Name.Local != "Mob" {
			return
		}
		m := MobDef{Unique: attr(se, "uniquename"), Category: attr(se, "mobtypecategory")}
		m.Tier, _ = strconv.Atoi(attr(se, "tier"))
		tag := attr(se, "namelocatag")
		if tag == "" {
			tag = "@MOB_" + m.Unique
		}
		need[tag] = true
		mobs = append(mobs, m)
		tags = append(tags, tag)
	})
	if err == nil && len(mobs) == 0 {
		err = errors.New("mobs 里一只怪都没有")
	}
	return mobs, tags, err
}

func eachStart(x []byte, f func(xml.StartElement)) error {
	dec := xml.NewDecoder(bytes.NewReader(x))
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if se, ok := tok.(xml.StartElement); ok {
			f(se)
		}
	}
}

// parseZH 流式读本地化表(解开后几十 MB),只留 need 里那些键的简体中文
func parseZH(x []byte, need map[string]bool) (map[string]string, error) {
	out := map[string]string{}
	dec := xml.NewDecoder(bytes.NewReader(x))
	var tuid, lang string
	inSeg := false
	var seg strings.Builder
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "tu":
				tuid = attr(t, "tuid")
			case "tuv":
				lang = attr(t, "lang")
			case "seg":
				inSeg = need[tuid] && lang == "ZH-CN"
				seg.Reset()
			}
		case xml.CharData:
			if inSeg {
				seg.Write(t)
			}
		case xml.EndElement:
			if t.Name.Local == "seg" && inSeg {
				out[tuid] = strings.TrimSpace(seg.String())
				inSeg = false
			}
		}
	}
}

func attr(se xml.StartElement, name string) string {
	for _, a := range se.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

// dumpGameData 把从游戏目录读到的表写成内嵌用的 gzip JSON
func dumpGameData(d gameData, out string) error {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if err := json.NewEncoder(gz).Encode(d); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	return os.WriteFile(out, buf.Bytes(), 0o644)
}
