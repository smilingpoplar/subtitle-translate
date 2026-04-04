package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/asticode/go-astisub"
	"github.com/joho/godotenv"
	"github.com/schollz/progressbar/v3"
	"github.com/smilingpoplar/translate/config"
	"github.com/smilingpoplar/translate/translator"
	"github.com/smilingpoplar/translate/util"
	"github.com/spf13/cobra"
)

var (
	input     string
	output    string
	tolang    string
	align     bool
	bilingual bool
	service   string
	envfile   string
	glossfile string
	proxy     string
)

func main() {
	cmd := initCmd()
	if err := cmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func initCmd() *cobra.Command {
	cmd := &cobra.Command{
		Short:                 "translate subtitle file",
		Use:                   "subtitle-translate -i input.srt -o output.srt -b",
		DisableFlagsInUseLine: true,
		SilenceErrors:         true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := initEnv(); err != nil {
				return err
			}
			return translate(args)
		},
	}

	cmd.Flags().StringVarP(&input, "input", "i", "", "required, input subtitle file, .srt or .vtt")
	cmd.MarkFlagRequired("input")
	cmd.Flags().StringVarP(&output, "output", "o", "", "required, output subtitle file, .srt or .vtt")
	cmd.MarkFlagRequired("output")
	cmd.Flags().StringVarP(&tolang, "tolang", "t", "zh-CN", "target language")
	cmd.Flags().BoolVarP(&align, "align", "a", false, "split each subtitle cue by punctuation and redistribute timestamps")
	cmd.Flags().BoolVarP(&bilingual, "bilingual", "b", false, "output both monolingual and bilingual subtitles")
	services := fmt.Sprintf("translate service, eg. %s", strings.Join(config.GetAllServiceNames(), ", "))
	cmd.Flags().StringVarP(&service, "service", "s", "google", services)
	cmd.Flags().StringVarP(&envfile, "envfile", "e", "", "env file, search .env upwards if not set")
	cmd.Flags().StringVarP(&glossfile, "glossfile", "g", "", "csv file for glossary")
	cmd.Flags().StringVarP(&proxy, "proxy", "p", "", `http or socks5 proxy,
eg. http://127.0.0.1:7890 or socks5://127.0.0.1:7890`)

	return cmd
}

func initEnv() error {
	filename := envfile
	if filename == "" {
		filename = ".env"
	}

	path, err := util.FileExistsInParentDirs(filename)
	if err != nil { // 文件不存在
		if envfile != "" {
			return fmt.Errorf("error envfile: %w", err)
		}
		return nil
	}

	if err := godotenv.Load(path); err != nil {
		if envfile != "" {
			return fmt.Errorf("error loading envfile: %w", err)
		}
	} else if envfile == "" {
		fmt.Fprintf(os.Stderr, "using env file: %s\n", path)
	}
	return nil
}

func translate(args []string) error {
	subs, err := astisub.OpenFile(input)
	if err != nil {
		return err
	}

	frags := subsToFrags(subs)
	if align {
		// Keep alignment simple: split each cue by punctuation and
		// distribute cue time proportionally (similar to qwen3asr/whisper.cpp).
		frags = splitFragsByPunctuation(frags, "。！？!?；;.")
	}

	texts := make([]string, 0, len(frags))
	for _, frag := range frags {
		texts = append(texts, frag.text)
	}

	glossary, err := util.LoadGlossary(glossfile)
	if err != nil {
		return err
	}
	t, err := translator.GetTranslator(service, proxy, glossary)
	if err != nil {
		return err
	}
	if c, ok := t.(io.Closer); ok {
		defer c.Close()
	}

	o, ok := t.(translator.TranslationObserver)
	if ok {
		bar := progressbar.NewOptions(
			len(texts),
			progressbar.OptionSetDescription("Translating: "),
			progressbar.OptionShowElapsedTimeOnFinish(),
			// options from progressbar.Default()
			progressbar.OptionSetWriter(os.Stderr),
			progressbar.OptionSetWidth(10),
			progressbar.OptionShowTotalBytes(true),
			progressbar.OptionThrottle(65*time.Millisecond),
			progressbar.OptionShowCount(),
			progressbar.OptionShowIts(),
			progressbar.OptionOnCompletion(func() {
				fmt.Fprint(os.Stderr, "\n")
			}),
			progressbar.OptionSpinnerType(14),
			progressbar.OptionFullWidth(),
			progressbar.OptionSetRenderBlankState(true),
		)
		o.OnTranslated(func(translated []string) error {
			bar.Add(len(translated))
			return nil
		})
	}

	translated, err := t.Translate(texts, tolang)
	if err != nil {
		return err
	}
	if len(translated) != len(texts) {
		return fmt.Errorf("error translating subtitles: texts len %d, translated len %d", len(texts), len(translated))
	}

	subs = fragsToSubs(frags, translated, false)
	if err := subs.Write(output); err != nil {
		return err
	}

	if bilingual { // 额外写入双语字幕
		output2 := bilingualOutputName(output)
		subs = fragsToSubs(frags, translated, true)
		if err := subs.Write(output2); err != nil {
			return err
		}
	}

	return nil
}

type Frag struct {
	startAt time.Duration
	endAt   time.Duration
	text    string
}

func subsToFrags(subs *astisub.Subtitles) []Frag {
	frags := make([]Frag, 0, len(subs.Items))
	for _, item := range subs.Items {
		frags = append(frags, Frag{
			startAt: item.StartAt,
			endAt:   item.EndAt,
			text:    getText(item),
		})
	}

	return frags
}

func getText(item *astisub.Item) string {
	var parts []string
	for _, line := range item.Lines {
		for _, lineItem := range line.Items {
			if lineItem.Text != "" {
				parts = append(parts, lineItem.Text)
			}
		}
	}
	return strings.Join(parts, " ")
}

func fragsToSubs(frags []Frag, translated []string, bilingual bool) *astisub.Subtitles {
	subs := astisub.NewSubtitles()
	subs.Items = make([]*astisub.Item, 0, len(frags))
	for _, frag := range frags {
		subs.Items = append(subs.Items, &astisub.Item{
			StartAt: frag.startAt,
			EndAt:   frag.endAt,
			Lines: []astisub.Line{
				{Items: []astisub.LineItem{{Text: frag.text}}},
			},
		})
	}

	for i, item := range subs.Items {
		var lines []astisub.Line
		if bilingual {
			lines = item.Lines
		}
		item.Lines = append(lines, astisub.Line{Items: []astisub.LineItem{{Text: translated[i]}}})
	}
	return subs
}

func bilingualOutputName(output string) string {
	ext := filepath.Ext(output)
	base := strings.TrimSuffix(output, ext)
	return base + ".dual" + ext
}

func splitFragsByPunctuation(frags []Frag, punctuation string) []Frag {
	if punctuation == "" {
		return frags
	}

	out := make([]Frag, 0, len(frags))
	for _, frag := range frags {
		if frag.endAt <= frag.startAt {
			out = append(out, frag)
			continue
		}

		parts := splitTextByPunctuation(frag.text, punctuation)
		if len(parts) <= 1 {
			out = append(out, frag)
			continue
		}

		totalRunes := 0
		for _, part := range parts {
			totalRunes += len([]rune(part))
		}
		if totalRunes == 0 {
			out = append(out, frag)
			continue
		}

		startAt := frag.startAt
		duration := frag.endAt - frag.startAt
		for i, part := range parts {
			endAt := frag.endAt
			if i < len(parts)-1 {
				ratio := float64(len([]rune(part))) / float64(totalRunes)
				partDuration := time.Duration(float64(duration) * ratio)
				endAt = startAt + partDuration
				if endAt <= startAt {
					endAt = startAt + 200*time.Millisecond
				}
				if endAt > frag.endAt {
					endAt = frag.endAt
				}
			}

			out = append(out, Frag{
				startAt: startAt,
				endAt:   endAt,
				text:    part,
			})
			startAt = endAt
		}
	}
	return out
}

func splitTextByPunctuation(text, punctuation string) []string {
	var (
		parts []string
		buf   []rune
	)
	for _, r := range text {
		buf = append(buf, r)
		if strings.ContainsRune(punctuation, r) {
			part := strings.TrimSpace(string(buf))
			if part != "" {
				parts = append(parts, part)
			}
			buf = buf[:0]
		}
	}

	if rest := strings.TrimSpace(string(buf)); rest != "" {
		parts = append(parts, rest)
	}
	return parts
}
