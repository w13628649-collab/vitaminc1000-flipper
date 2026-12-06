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

// 技能编号 → 名字。
//
// 血量变化事件里的技能编号是 spells.xml 里技能(passivespell / activespell / togglespell,
// 注释掉的不算)按文档顺序排的下标。**每次游戏更新都可能整体错位**:拿 1.32.030 的表去对
// 1.32.040 的录包,弩、诅咒法杖、灵魂猎手的技能各自对得上,换一段就全错了。所以启动时直接从
// 游戏安装目录读当前版本的 spells.bin / localization.bin;读不到才用内嵌的那份
// (`albion-dps -dump-spells cmd/dps/spells.json.gz` 从当前安装生成)。
//
// .bin 是 DES-CBC 加密的 gzip XML,密钥是社区公开的(ao-data/ao-bin-dumps 的 BinaryDecrypter),
// 只用来读游戏自带的静态数据

//go:embed spells.json.gz
var spellsGz []byte

var (
	binKey = []byte{48, 239, 114, 71, 66, 242, 4, 50}
	binIV  = []byte{14, 166, 220, 137, 219, 237, 220, 79}
)

type spellTable struct {
	mu     sync.RWMutex
	rows   [][2]string // [唯一名, 中文名]
	source string      // 「游戏目录 …」或「内嵌(…)」,状态栏显示
}

var spells spellTable

func (t *spellTable) set(rows [][2]string, source string) {
	t.mu.Lock()
	t.rows, t.source = rows, source
	t.mu.Unlock()
}

// loadEmbedded 装内嵌的兜底表
func (t *spellTable) loadEmbedded() {
	zr, err := gzip.NewReader(bytes.NewReader(spellsGz))
	if err != nil {
		return
	}
	var rows [][2]string
	if json.NewDecoder(zr).Decode(&rows) == nil {
		t.set(rows, fmt.Sprintf("内嵌表(%d 个,游戏更新后可能错位)", len(rows)))
	}
}

// Source 是技能表从哪来的
func (t *spellTable) Source() string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.source
}

// spellName 给界面显示的技能名:中文名,没有就唯一名;-1 是没带技能编号的(多半是普攻)
func spellName(i int) string {
	spells.mu.RLock()
	defer spells.mu.RUnlock()
	switch {
	case i == -1:
		return "普攻等(无技能编号)"
	case i >= 0 && i < len(spells.rows):
		if spells.rows[i][1] != "" {
			return spells.rows[i][1]
		}
		return spells.rows[i][0]
	}
	return "技能 #" + strconv.Itoa(i)
}

// loadGameSpells 从游戏安装目录(放 Albion-Online.exe 的那层)读当前版本的技能表
func loadGameSpells(gameDir string) ([][2]string, error) {
	data := filepath.Join(gameDir, "Albion-Online_Data", "StreamingAssets", "GameData")
	sx, err := readBin(filepath.Join(data, "spells.bin"))
	if err != nil {
		return nil, err
	}
	list, need, err := parseSpells(sx)
	if err != nil {
		return nil, err
	}
	lx, err := readBin(filepath.Join(data, "localization.bin"))
	if err != nil {
		return nil, err
	}
	zh, err := parseZH(lx, need)
	if err != nil {
		return nil, err
	}
	rows := make([][2]string, len(list))
	for i, s := range list {
		rows[i] = [2]string{s.unique, zh[s.tag]}
	}
	return rows, nil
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

// parseSpells 按文档顺序列出全部技能(XML 解析器自然跳过注释掉的),以及要查哪些本地化键
func parseSpells(x []byte) ([]spellDef, map[string]bool, error) {
	var list []spellDef
	need := map[string]bool{}
	dec := xml.NewDecoder(bytes.NewReader(x))
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch se.Name.Local {
		case "passivespell", "activespell", "togglespell":
		default:
			continue
		}
		s := spellDef{}
		for _, a := range se.Attr {
			switch a.Name.Local {
			case "uniquename":
				s.unique = a.Value
			case "namelocatag":
				s.tag = a.Value
			}
		}
		if s.tag == "" {
			s.tag = "@SPELLS_" + s.unique
		}
		need[s.tag] = true
		list = append(list, s)
	}
	if len(list) == 0 {
		return nil, nil, errors.New("spells 里一个技能都没有")
	}
	return list, need, nil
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

// dumpSpells 把从游戏目录读到的表写成内嵌用的 gzip JSON
func dumpSpells(rows [][2]string, out string) error {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if err := json.NewEncoder(gz).Encode(rows); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	return os.WriteFile(out, buf.Bytes(), 0o644)
}
