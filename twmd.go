package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	URL "net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	twitterscraper "github.com/jeffrey12cali/twitter-scraper"
	"github.com/mmpx12/optionparser"
)

const maxConsecutiveSkips = 3

var (
	usr      string
	format   string
	proxy    string
	update   bool
	onlyrtw  bool
	onlymtw  bool
	isSearch bool
	vidz     bool
	imgs     bool
	urlOnly  bool
	debug    bool
	version  = "1.16.0"
	scraper  *twitterscraper.Scraper
	client   *http.Client
	size     = "orig"
	datefmt  = "2006-01-02"

	// Queue limiter: Allows a MAXIMUM of 3 downloads at the exact same time
	downloadSem = make(chan struct{}, 3)
)

// prepareImageURL safely injects the ?name=orig parameter without corrupting existing query strings.
func prepareImageURL(rawURL string, targetSize string) string {
	parsed, err := URL.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	q := parsed.Query()
	if targetSize == "orig" || targetSize == "small" || targetSize == "large" || targetSize == "medium" {
		q.Set("name", targetSize)
	}
	parsed.RawQuery = q.Encode()
	return parsed.String()
}

// resolveMediaTarget builds the clean fetch URL, directory, filename, and full path synchronously
// so we can check for consecutive already-downloaded files in exact chronological tweet order.
func resolveMediaTarget(tweet interface{}, rawURL string, filetype string, output string) (urlToFetch, dir, name, targetPath string) {
	if strings.HasPrefix(filetype, "img") || filetype == "rtimg" {
		urlToFetch = prepareImageURL(rawURL, size)
	} else {
		urlToFetch = strings.Split(rawURL, "?")[0]
	}

	segments := strings.Split(urlToFetch, "/")
	name = segments[len(segments)-1]
	if strings.Contains(name, "?") {
		name = strings.Split(name, "?")[0]
	}

	if format != "" {
		formattedPrefix := getFormat(tweet)
		if formattedPrefix != "" {
			name = formattedPrefix + "_" + name
		}
	}

	dir = output + "/img"
	if strings.Contains(filetype, "video") {
		dir = output + "/video"
	}

	targetPath = dir + "/" + name
	return
}

func download(wg *sync.WaitGroup, urlToFetch string, dir string, name string) {
	// Keep the queue limiter so we don't spawn 50 aria2 instances and crash your PC
	downloadSem <- struct{}{}
	defer func() { <-downloadSem }()
	defer wg.Done()

	if urlOnly {
		fmt.Println(urlToFetch)
		return
	}

	os.MkdirAll(dir, os.ModePerm)

	// Tell Go to run aria2c.exe in the background
	cmd := exec.Command("aria2c",
		"--console-log-level=error",
		"--summary-interval=0",
		"-x", "16",
		"-s", "16",
		"-d", dir,
		"-o", name,
		urlToFetch,
	)

	err := cmd.Run()
	if err != nil {
		fmt.Printf("[ERROR] aria2c failed to download %s: %v\n", name, err)
		return
	}

	fmt.Println("Downloaded " + name + " (via aria2)")
}

// processTweet returns true if it hits maxConsecutiveSkips existing files in a row (when -U is enabled).
func processTweet(wg *sync.WaitGroup, tweet interface{}, output string, rt bool, consecutiveSkips *int) bool {
	var id string
	var isRetweet bool
	var photos []twitterscraper.Photo
	var videos []twitterscraper.Video

	switch t := tweet.(type) {
	case *twitterscraper.TweetResult:
		id = t.ID
		isRetweet = t.IsRetweet
		photos = t.Photos
		videos = t.Videos
		if isRetweet && t.RetweetedStatus != nil {
			if len(photos) == 0 {
				photos = t.RetweetedStatus.Photos
			}
			if len(videos) == 0 {
				videos = t.RetweetedStatus.Videos
			}
		}
	case *twitterscraper.Tweet:
		id = t.ID
		isRetweet = t.IsRetweet
		photos = t.Photos
		videos = t.Videos
		if isRetweet && t.RetweetedStatus != nil {
			if len(photos) == 0 {
				photos = t.RetweetedStatus.Photos
			}
			if len(videos) == 0 {
				videos = t.RetweetedStatus.Videos
			}
		}
	default:
		return false
	}

	// Skip if it's a retweet and the user didn't ask for retweets
	if isRetweet && !rt && !onlyrtw {
		if debug {
			fmt.Printf("[DEBUG] Skipping %s: Retweet ignored\n", id)
		}
		return false
	}
	// Skip if it's NOT a retweet but the user asked ONLY for retweets
	if onlyrtw && !isRetweet {
		if debug {
			fmt.Printf("[DEBUG] Skipping %s: Not a retweet (-R active)\n", id)
		}
		return false
	}

	type mediaCandidate struct {
		rawURL   string
		filetype string
	}
	var candidates []mediaCandidate

	if imgs {
		for _, p := range photos {
			if strings.Contains(p.URL, "video_thumb/") {
				continue
			}
			ftype := "img"
			if isRetweet {
				ftype = "rtimg"
			}
			candidates = append(candidates, mediaCandidate{rawURL: p.URL, filetype: ftype})
		}
	}

	if vidz {
		for _, v := range videos {
			ftype := "video"
			if isRetweet {
				ftype = "rtvideo"
			}
			candidates = append(candidates, mediaCandidate{rawURL: v.URL, filetype: ftype})
		}
	}

	for _, item := range candidates {
		urlToFetch, dir, name, targetPath := resolveMediaTarget(tweet, item.rawURL, item.filetype, output)

		if update {
			if _, err := os.Stat(targetPath); err == nil {
				*consecutiveSkips++
				if debug {
					fmt.Printf("[DEBUG] Skipped existing file (%d/%d): %s\n", *consecutiveSkips, maxConsecutiveSkips, targetPath)
				} else {
					fmt.Printf("[SKIP] Already exists (%d/%d): %s\n", *consecutiveSkips, maxConsecutiveSkips, name)
				}

				if *consecutiveSkips >= maxConsecutiveSkips {
					return true
				}
				continue
			}
			// Found a brand-new file to download, so reset the consecutive counter
			*consecutiveSkips = 0
		}

		wg.Add(1)
		go download(wg, urlToFetch, dir, name)
	}

	return false
}

func parseUserList(raw string) []string {
	// Split on commas or whitespace so both -u "accA,accB" and -u "accA accB" work
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t'
	})
	var users []string
	for _, u := range fields {
		cleaned := strings.TrimPrefix(strings.TrimSpace(u), "@")
		if cleaned != "" {
			users = append(users, cleaned)
		}
	}
	return users
}

func scrapeAccount(targetUser string, baseOutput string, nbrs int, startCursor string, retweet bool, delay64 int64) {
	accountOutput := targetUser
	if baseOutput != "" {
		accountOutput = strings.TrimRight(baseOutput, "/\\") + "/" + targetUser
	}
	if vidz {
		os.MkdirAll(accountOutput+"/video", os.ModePerm)
	}
	if imgs {
		os.MkdirAll(accountOutput+"/img", os.ModePerm)
	}

	fmt.Printf("\n=======================================================\n")
	fmt.Printf("Accessing x.com/%s profile timeline...\n", targetUser)
	fmt.Printf("=======================================================\n")

	profile, err := scraper.GetProfile(targetUser)
	if err != nil {
		fmt.Printf("[ERROR] Failed to fetch profile for %s (skipping account): %v\n", targetUser, err)
		return
	}
	fmt.Printf("[DEBUG] Successfully connected to profile: %s (Total Tweets: %d)\n", profile.Name, profile.TweetsCount)

	var wg sync.WaitGroup
	batchSize := 20
	totalFetched := 0
	emptyCount := 0
	consecutiveSkips := 0
	cur := startCursor

	for {
		if totalFetched >= nbrs {
			fmt.Printf("\n[INFO] Reached requested tweet limit (%d) for %s\n", nbrs, targetUser)
			break
		}

		var tweetsSlice []*twitterscraper.Tweet
		var nextCursor string
		var err error

		if isSearch {
			searchQuery := fmt.Sprintf("from:%s", targetUser)
			tweetsSlice, nextCursor, err = scraper.FetchSearchTweets(searchQuery, batchSize, cur)
		} else if onlymtw {
			tweetsSlice, nextCursor, err = scraper.FetchMediaTweets(targetUser, batchSize, cur)
		} else {
			tweetsSlice, nextCursor, err = scraper.FetchTweets(targetUser, batchSize, cur)
		}

		if err != nil {
			fmt.Printf("\n[ERROR] API rejected the request for %s at cursor '%s': %v\n", targetUser, cur, err)
			break
		}

		if len(tweetsSlice) == 0 {
			emptyCount++
			if debug {
				fmt.Printf("[DEBUG] Empty batch received for %s. (Strike %d/3)\n", targetUser, emptyCount)
			}

			if emptyCount >= 3 {
				fmt.Printf("\n[FATAL ERROR] Twitter returned 3 empty pages in a row for %s.\n", targetUser)
				fmt.Println("This usually means X.com changed their timeline JSON structure or no further tweets are accessible.")
				break
			}

			if nextCursor == "" || nextCursor == cur {
				fmt.Printf("\n[INFO] Reached the end of available profile timeline for %s.\n", targetUser)
				break
			}
			cur = nextCursor

			if delay64 > 0 {
				time.Sleep(time.Duration(delay64) * time.Second)
			}
			continue
		}

		emptyCount = 0
		upToDateTriggered := false

		for _, tweet := range tweetsSlice {
			if debug {
				fmt.Printf("[DEBUG] Processing Tweet ID: %s\n", tweet.ID)
			} else {
				fmt.Printf("Found tweet: %s\n", tweet.ID)
			}

			if processTweet(&wg, tweet, accountOutput, retweet, &consecutiveSkips) {
				fmt.Printf("\n[INFO] Encountered %d consecutive already-downloaded files for %s. Account is up to date!\n", maxConsecutiveSkips, targetUser)
				upToDateTriggered = true
				break
			}
			totalFetched++
			if totalFetched >= nbrs {
				break
			}
		}

		// Always wait for any in-flight downloads queued before stopping or moving to the next batch
		wg.Wait()

		if upToDateTriggered {
			break
		}

		if nextCursor == "" || nextCursor == cur {
			fmt.Printf("\n[INFO] Reached the end of available profile timeline for %s.\n", targetUser)
			break
		}

		fmt.Printf("\n--- Batch Complete (%s) ---\nNext Cursor: %s\n----------------------\n", targetUser, nextCursor)
		cur = nextCursor

		if delay64 > 0 {
			time.Sleep(time.Duration(delay64) * time.Second)
		}
	}
}

func processCookieString(cookieStr string) []*http.Cookie {
	cookiePairs := strings.Split(cookieStr, "; ")
	cookies := make([]*http.Cookie, 0)
	expiresTime := time.Now().AddDate(1, 0, 0)

	for _, pair := range cookiePairs {
		parts := strings.SplitN(pair, "=", 2)
		if len(parts) != 2 {
			continue
		}

		name := parts[0]
		value := strings.Trim(parts[1], "\"")

		cookie := &http.Cookie{
			Name:     name,
			Value:    value,
			Path:     "/",
			Domain:   ".x.com",
			Expires:  expiresTime,
			HttpOnly: true,
			Secure:   true,
		}

		cookies = append(cookies, cookie)
	}
	return cookies
}

func askPass() {
	for {
		var auth_token, ct0 string
		fmt.Println(`  ╔═══════════════════════════════════════════════════════════════╗
  ║                                                               ║
  ║  Log in using a browser and find auth_token and ct0 cookies.  ║
  ║  (via Inspect → Storage → Cookies).                           ║
  ║                                                               ║
  ╚═══════════════════════════════════════════════════════════════╝`)
		fmt.Println()
		fmt.Printf("auth_token cookie: ")
		fmt.Scanln(&auth_token)
		fmt.Printf("ct0 cookie: ")
		fmt.Scanln(&ct0)
		scraper.SetAuthToken(twitterscraper.AuthToken{Token: auth_token, CSRFToken: ct0})
		if !scraper.IsLoggedIn() {
			fmt.Println("Bad Cookies.")
			continue
		}
		cookies := scraper.GetCookies()
		js, _ := json.Marshal(cookies)
		f, _ := os.OpenFile("twmd_cookies.json", os.O_WRONLY|os.O_TRUNC|os.O_CREATE, 0666)
		defer f.Close()
		f.Write(js)
		break
	}
}

func Login(useCookies bool) {
	if useCookies {
		if _, err := os.Stat("twmd_cookies.json"); errors.Is(err, fs.ErrNotExist) {
			fmt.Print("Enter cookies string: ")
			var cookieStr string
			cookieStr, _ = bufio.NewReader(os.Stdin).ReadString('\n')
			cookieStr = strings.TrimSpace(cookieStr)

			cookies := processCookieString(cookieStr)
			scraper.SetCookies(cookies)

			js, _ := json.MarshalIndent(cookies, "", "  ")
			f, _ := os.OpenFile("twmd_cookies.json", os.O_WRONLY|os.O_TRUNC|os.O_CREATE, 0666)
			defer f.Close()
			f.Write(js)
		} else {
			f, _ := os.Open("twmd_cookies.json")
			var cookies []*http.Cookie
			json.NewDecoder(f).Decode(&cookies)
			f.Close()
			scraper.SetCookies(cookies)
			fmt.Println("Is Logged In:", scraper.IsLoggedIn())
		}
	} else {
		if _, err := os.Stat("twmd_cookies.json"); errors.Is(err, fs.ErrNotExist) {
			askPass()
		} else {
			f, _ := os.Open("twmd_cookies.json")
			var cookies []*http.Cookie
			json.NewDecoder(f).Decode(&cookies)
			f.Close()
			scraper.SetCookies(cookies)
		}
	}

	if !scraper.IsLoggedIn() {
		fmt.Println("Invalid cookies. Please try again.")
		os.Remove("twmd_cookies.json")
		if useCookies {
			Login(useCookies)
		} else {
			askPass()
		}
	} else {
		fmt.Println("Logged in successfully.")
	}
}

func getFormat(tweet interface{}) string {
	var tweetResult *twitterscraper.TweetResult
	var tweetObj *twitterscraper.Tweet

	switch t := tweet.(type) {
	case *twitterscraper.TweetResult:
		tweetResult = t
	case *twitterscraper.Tweet:
		tweetObj = t
	default:
		return ""
	}

	pattern := `[/\\:*?"<>|]`
	regex, err := regexp.Compile(pattern)
	if err != nil {
		return ""
	}

	replacer := map[string]string{}

	if tweetResult != nil {
		replacer["{DATE}"] = time.Unix(tweetResult.Timestamp, 0).Format(datefmt)
		replacer["{NAME}"] = tweetResult.Name
		replacer["{USERNAME}"] = tweetResult.Username
		replacer["{TITLE}"] = sanitizeText(tweetResult.Text, regex, 255)
		replacer["{ID}"] = tweetResult.ID
	} else if tweetObj != nil {
		replacer["{DATE}"] = time.Unix(tweetObj.Timestamp, 0).Format(datefmt)
		replacer["{NAME}"] = tweetObj.Name
		replacer["{USERNAME}"] = tweetObj.Username
		replacer["{TITLE}"] = sanitizeText(tweetObj.Text, regex, 255)
		replacer["{ID}"] = tweetObj.ID
	}

	formatNew := format
	for key, val := range replacer {
		formatNew = strings.ReplaceAll(formatNew, key, val)
	}
	return formatNew
}

func sanitizeText(text string, regex *regexp.Regexp, maxLen int) string {
	cleaned := ""
	for _, char := range text {
		charStr := string(char)
		if regex.MatchString(charStr) {
			charStr = "_"
		}
		if utf8.RuneCountInString(cleaned)+utf8.RuneCountInString(charStr) > maxLen {
			break
		}
		cleaned += charStr
	}
	return cleaned
}

func main() {
	var nbr, single, output, delay, cur string
	var retweet, all, printversion, nologo, login, useCookies, noreply bool
	op := optionparser.NewOptionParser()
	op.Banner = "twmd: Apiless twitter media downloader\n\nUsage:"
	op.On("-u", "--user USERNAMES", "User(s) to download (comma or quoted-space separated)", &usr)
	op.On("-t", "--tweet TWEET_ID", "Single tweet to download", &single)
	op.On("-n", "--nbr NBR", "Number of tweets to download", &nbr)
	op.On("-i", "--img", "Download images only", &imgs)
	op.On("-v", "--video", "Download videos only", &vidz)
	op.On("-a", "--all", "Download images and videos", &all)
	op.On("-r", "--retweet", "Download retweet too", &retweet)
	op.On("-z", "--url", "Print media url without download it", &urlOnly)
	op.On("-R", "--retweet-only", "Download only retweet", &onlyrtw)
	op.On("-M", "--mediatweet-only", "Download only media tweet", &onlymtw)
	op.On("-S", "--search", "Use Search API instead of Timeline", &isSearch)
	op.On("-s", "--size SIZE", "Choose size between small|normal|large (default large)", &size)
	op.On("-U", "--update", "Download missing tweet only (stops after 3 consecutive existing files)", &update)
	op.On("-o", "--output DIR", "Output directory", &output)
	op.On("-f", "--file-format FORMAT", "Formatted name for the downloaded file", &format)
	op.On("-d", "--date-format FORMAT", "Apply custom date format", &datefmt)
	op.On("-L", "--login", "Login (needed for NSFW tweets)", &login)
	op.On("-C", "--cookies", "Use cookies for authentication", &useCookies)
	op.On("-p", "--proxy PROXY", "Use proxy (proto://ip:port)", &proxy)
	op.On("-V", "--version", "Print version and exit", &printversion)
	op.On("-B", "--no-banner", "Don't print banner", &nologo)
	op.On("-D", "--delay SECOND(S)", "Use specified seconds delay", &delay)
	op.On("-c", "--cur CURSOR position", "Use for specifying starting point", &cur)
	op.On("-Y", "--no-reply", "Ignore replies", &noreply)
	op.On("-g", "--debug", "Enable detailed debug logging", &debug)
	op.Parse()

	if printversion {
		fmt.Println("version:", version)
		os.Exit(1)
	}

	op.Logo("twmd", "elite", nologo)
	if usr == "" && single == "" {
		fmt.Println("You must specify an user (-u --user) or a tweet (-t --tweet)")
		op.Help()
		os.Exit(1)
	}
	if all {
		vidz = true
		imgs = true
	}
	if !vidz && !imgs && single == "" {
		fmt.Println("You must specify what to download.")
		op.Help()
		os.Exit(1)
	}

	if size == "large" {
		size = "orig"
	}

	client = &http.Client{
		Timeout: 0,
		Transport: &http.Transport{
			DialContext: (&net.Dialer{
				Timeout: 15 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			DisableKeepAlives:     false,
		},
	}
	if proxy != "" {
		proxyURL, _ := URL.Parse(proxy)
		client.Transport.(*http.Transport).Proxy = http.ProxyURL(proxyURL)
	}

	scraper = twitterscraper.New()
	scraper.WithReplies(!noreply)
	scraper.SetProxy(proxy)

	if login || useCookies {
		Login(useCookies)
	}

	if single != "" {
		if output == "" {
			output = "./"
		} else {
			os.MkdirAll(output, os.ModePerm)
		}
		tweet, err := scraper.GetTweet(single)
		if err != nil || tweet == nil {
			fmt.Printf("[ERROR] Could not retrieve tweet %s: %v\n", single, err)
			os.Exit(1)
		}
		var singleWg sync.WaitGroup
		dummySkips := 0
		processTweet(&singleWg, tweet, output, true, &dummySkips)
		singleWg.Wait()
		os.Exit(0)
	}

	if nbr == "" {
		nbr = "3000"
	}
	nbrs, _ := strconv.Atoi(nbr)

	if delay == "" {
		delay = "0"
	}
	delay64, _ := strconv.ParseInt(delay, 10, 64)
	scraper.WithDelay(delay64)

	users := parseUserList(usr)
	if len(users) == 0 {
		fmt.Println("[ERROR] No valid usernames provided.")
		os.Exit(1)
	}

	// Only apply a manual starting cursor if scraping a single account
	for i, targetUser := range users {
		startCur := ""
		if len(users) == 1 {
			startCur = cur
		}
		scrapeAccount(targetUser, output, nbrs, startCur, retweet, delay64)

		// Respect the delay before moving on to the next account
		if i < len(users)-1 && delay64 > 0 {
			time.Sleep(time.Duration(delay64) * time.Second)
		}
	}

	fmt.Println("\n[INFO] All requested accounts finished processing.")
}