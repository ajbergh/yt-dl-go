package youtube

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/dop251/goja"
)

func (c *Client) decipherURL(ctx context.Context, videoID string, cipher string) (string, error) {
	if cipher == "" {
		return "", ErrCipherNotFound
	}
	params, err := url.ParseQuery(cipher)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrCipherNotFound, err)
	}

	rawURL := params.Get("url")
	sParam := params.Get("s")
	spParam := params.Get("sp")
	if rawURL == "" || sParam == "" || spParam == "" {
		return "", fmt.Errorf("%w: incomplete signature cipher", ErrCipherNotFound)
	}

	uri, err := url.Parse(rawURL)
	if err != nil || uri.Scheme == "" || uri.Host == "" {
		return "", fmt.Errorf("%w: invalid cipher URL", ErrCipherNotFound)
	}
	query := uri.Query()

	config, err := c.getPlayerConfig(ctx, videoID)
	if err != nil {
		return "", err
	}

	// decrypt s-parameter
	bs, err := config.decrypt([]byte(sParam))
	if err != nil {
		return "", err
	}
	query.Add(spParam, string(bs))

	query, err = c.decryptNParam(config, query)
	if err != nil {
		return "", err
	}

	uri.RawQuery = query.Encode()

	return uri.String(), nil
}

// see https://github.com/kkdai/youtube/pull/244
func (c *Client) unThrottle(ctx context.Context, videoID string, urlString string) (string, error) {
	uri, err := url.Parse(urlString)
	if err != nil {
		return "", err
	}
	query := uri.Query()

	// for debugging
	if artifactsFolder != "" {
		writeArtifact("video-"+videoID+".url", []byte(uri.String()))
	}

	// Most direct formats do not need n-parameter unthrottling. Avoid fetching
	// the embed page and player JavaScript when there is nothing to decode.
	if query.Get("n") == "" {
		return urlString, nil
	}

	config, err := c.getPlayerConfig(ctx, videoID)
	if err != nil {
		return "", err
	}

	query, err = c.decryptNParam(config, query)
	if err != nil {
		return "", err
	}

	uri.RawQuery = query.Encode()
	return uri.String(), nil
}

func (c *Client) decryptNParam(config playerConfig, query url.Values) (url.Values, error) {
	// decrypt n-parameter
	nSig := query.Get("n")
	log := Logger.With("n", nSig)

	if nSig != "" {
		nDecoded, err := config.decodeNsig(nSig)
		if err != nil {
			return nil, fmt.Errorf("unable to decode nSig: %w", err)
		}
		query.Set("n", nDecoded)
		log = log.With("decoded", nDecoded)
	}

	log.Debug("nParam")

	return query, nil
}

const (
	jsvarStr   = "[a-zA-Z_\\$][a-zA-Z_0-9]*"
	reverseStr = ":function\\(a\\)\\{" +
		"(?:return )?a\\.reverse\\(\\)" +
		"\\}"
	spliceStr = ":function\\(a,b\\)\\{" +
		"a\\.splice\\(0,b\\)" +
		"\\}"
	swapStr = ":function\\(a,b\\)\\{" +
		"var c=a\\[0\\];a\\[0\\]=a\\[b(?:%a\\.length)?\\];a\\[b(?:%a\\.length)?\\]=c(?:;return a)?" +
		"\\}"
)

var (
	nFunctionNameRegexp       = regexp.MustCompile(`\.get\("n"\)\)&&\(b=([a-zA-Z0-9_$]{1,8})\[(\d+)\](.+)\|\|([a-zA-Z0-9_$]{1,8})`)
	nFunctionDirectNameRegexp = regexp.MustCompile(`\.get\("n"\)\)&&\(b=([a-zA-Z0-9_$]{1,8})\(b\)`)
	actionsObjRegexp          = regexp.MustCompile(fmt.Sprintf(
		"var (%s)=\\{((?:(?:%s%s|%s%s|%s%s),?\\n?)+)\\};", jsvarStr, jsvarStr, swapStr, jsvarStr, spliceStr, jsvarStr, reverseStr))

	actionsFuncRegexp = regexp.MustCompile(fmt.Sprintf(
		"function(?: %s)?\\(a\\)\\{"+
			"a=a\\.split\\(\"\"\\);\\s*"+
			"((?:(?:a=)?%s\\.%s\\(a,\\d+\\);)+)"+
			"return a\\.join\\(\"\"\\)"+
			"\\}", jsvarStr, jsvarStr, jsvarStr))

	reverseRegexp = regexp.MustCompile(fmt.Sprintf("(?m)(?:^|,)(%s)%s", jsvarStr, reverseStr))
	spliceRegexp  = regexp.MustCompile(fmt.Sprintf("(?m)(?:^|,)(%s)%s", jsvarStr, spliceStr))
	swapRegexp    = regexp.MustCompile(fmt.Sprintf("(?m)(?:^|,)(%s)%s", jsvarStr, swapStr))
)

var sharedNSigCache = struct {
	mu       sync.RWMutex
	funcs    map[[32]byte]string
	programs map[[32]byte]*goja.Program
	decoded  map[string]string
}{
	funcs:    make(map[[32]byte]string),
	programs: make(map[[32]byte]*goja.Program),
	decoded:  make(map[string]string),
}

const nFunctionEvalTimeout = 2 * time.Second

func (config playerConfig) decodeNsig(encoded string) (string, error) {
	configHash := cachedPlayerConfigHash(config)
	sharedNSigCache.mu.RLock()
	prog := sharedNSigCache.programs[configHash]
	fBody, haveFunc := sharedNSigCache.funcs[configHash]
	cacheKey := string(configHash[:]) + "\x00" + encoded
	if cached, ok := sharedNSigCache.decoded[cacheKey]; ok {
		sharedNSigCache.mu.RUnlock()
		return cached, nil
	}
	sharedNSigCache.mu.RUnlock()

	if !haveFunc {
		var err error
		fBody, err = config.getNFunction()
		if err != nil {
			return "", err
		}
		compiled, compileErr := goja.Compile("nfunc.js", "myFunction="+fBody, false)
		sharedNSigCache.mu.Lock()
		if len(sharedNSigCache.funcs) >= 16 {
			sharedNSigCache.funcs = make(map[[32]byte]string)
			sharedNSigCache.programs = make(map[[32]byte]*goja.Program)
		}
		sharedNSigCache.funcs[configHash] = fBody
		if compileErr == nil {
			sharedNSigCache.programs[configHash] = compiled
			prog = compiled
		}
		sharedNSigCache.mu.Unlock()
	}

	var result string
	var err error
	if prog != nil {
		result, err = evalCompiledJavascript(prog, encoded)
	} else {
		result, err = evalJavascript(fBody, encoded)
	}
	if err != nil {
		return "", err
	}
	sharedNSigCache.mu.Lock()
	if len(sharedNSigCache.decoded) >= 512 {
		sharedNSigCache.decoded = make(map[string]string)
	}
	sharedNSigCache.decoded[cacheKey] = result
	sharedNSigCache.mu.Unlock()
	return result, nil
}

func evalCompiledJavascript(prog *goja.Program, arg string) (string, error) {
	const myName = "myFunction"

	vm := goja.New()
	timer := time.AfterFunc(nFunctionEvalTimeout, func() {
		vm.Interrupt("n-function execution timed out")
	})
	defer timer.Stop()

	_, err := vm.RunProgram(prog)
	if err != nil {
		return "", err
	}

	fn, ok := goja.AssertFunction(vm.Get(myName))
	if !ok {
		return "", errors.New("n-function did not evaluate to a callable function")
	}
	val, err := fn(goja.Undefined(), vm.ToValue(arg))
	if err != nil {
		return "", err
	}
	if val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
		return "", errors.New("n-function returned empty value")
	}

	return val.String(), nil
}

func evalJavascript(jsFunction, arg string) (string, error) {
	const myName = "myFunction"

	vm := goja.New()
	timer := time.AfterFunc(nFunctionEvalTimeout, func() {
		vm.Interrupt("n-function execution timed out")
	})
	defer timer.Stop()

	_, err := vm.RunString(myName + "=" + jsFunction)
	if err != nil {
		return "", err
	}

	fn, ok := goja.AssertFunction(vm.Get(myName))
	if !ok {
		return "", errors.New("n-function did not evaluate to a callable function")
	}
	val, err := fn(goja.Undefined(), vm.ToValue(arg))
	if err != nil {
		return "", err
	}
	if val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
		return "", errors.New("n-function returned empty value")
	}

	return val.String(), nil
}

func (config playerConfig) getNFunction() (string, error) {
	if nameResult := nFunctionNameRegexp.FindSubmatch(config); len(nameResult) > 0 {
		var name string
		if idx, _ := strconv.Atoi(string(nameResult[2])); idx == 0 {
			name = string(nameResult[4])
		} else {
			name = string(nameResult[1])
		}
		if body, err := config.extraFunction(name); err == nil {
			return body, nil
		}
	}
	if direct := nFunctionDirectNameRegexp.FindSubmatch(config); len(direct) > 1 {
		return config.extraFunction(string(direct[1]))
	}
	return "", errors.New("unable to extract n-function name")
}

func (config playerConfig) extraFunction(name string) (string, error) {
	// Support assignment ("name=function("), var declaration ("var name=function("),
	// and named function declaration ("function name(").
	var start int = -1
	for _, candidate := range [][]byte{
		[]byte(name + "=function("),
		[]byte("function " + name + "("),
	} {
		if idx := bytes.Index(config, candidate); idx >= 0 {
			start = idx
			break
		}
	}
	if start < 0 {
		return "", fmt.Errorf("unable to extract n-function body: looking for '%s=function('", name)
	}

	// start after the first curly bracket
	openOffset := bytes.IndexByte(config[start:], '{')
	if openOffset < 0 {
		return "", fmt.Errorf("unable to find opening brace for n-function '%s'", name)
	}
	pos := start + openOffset + 1

	var strChar byte

	// find the bracket closing the function
	brackets := 1
	for ; brackets > 0 && pos < len(config); pos++ {
		b := config[pos]
		switch b {
		case '{':
			if strChar == 0 {
				brackets++
			}
		case '}':
			if strChar == 0 {
				brackets--
			}
		case '`', '"', '\'':
			backslashes := 0
			for check := pos - 1; check >= start && config[check] == '\\'; check-- {
				backslashes++
			}
			if backslashes%2 == 1 {
				continue
			}
			if strChar == 0 {
				strChar = b
			} else if strChar == b {
				strChar = 0
			}
		}
	}
	if brackets != 0 {
		return "", fmt.Errorf("unterminated n-function body for '%s'", name)
	}

	return string(config[start:pos]), nil
}

func (config playerConfig) decrypt(cyphertext []byte) ([]byte, error) {
	operations, err := config.parseDecipherOps()
	if err != nil {
		return nil, err
	}

	// apply operations
	bs := []byte(cyphertext)
	for _, op := range operations {
		bs = op(bs)
	}

	return bs, nil
}

/*
parses decipher operations from https://youtube.com/s/player/4fbb4d5b/player_ias.vflset/en_US/base.js

var Mt={
splice:function(a,b){a.splice(0,b)},
reverse:function(a){a.reverse()},
EQ:function(a,b){var c=a[0];a[0]=a[b%a.length];a[b%a.length]=c}};

a=a.split("");
Mt.splice(a,3);
Mt.EQ(a,39);
Mt.splice(a,2);
Mt.EQ(a,1);
Mt.splice(a,1);
Mt.EQ(a,35);
Mt.EQ(a,51);
Mt.splice(a,2);
Mt.reverse(a,52);
return a.join("")
*/
func (config playerConfig) parseDecipherOps() (operations []DecipherOperation, err error) {
	objResult := actionsObjRegexp.FindSubmatch(config)
	funcResult := actionsFuncRegexp.FindSubmatch(config)
	if len(objResult) < 3 || len(funcResult) < 2 {
		return nil, fmt.Errorf("error parsing signature tokens (#obj=%d, #func=%d)", len(objResult), len(funcResult))
	}

	obj := objResult[1]
	objBody := objResult[2]
	funcBody := funcResult[1]

	var reverseKey, spliceKey, swapKey string

	if result := reverseRegexp.FindSubmatch(objBody); len(result) > 1 {
		reverseKey = string(result[1])
	}
	if result := spliceRegexp.FindSubmatch(objBody); len(result) > 1 {
		spliceKey = string(result[1])
	}
	if result := swapRegexp.FindSubmatch(objBody); len(result) > 1 {
		swapKey = string(result[1])
	}

	regex, err := regexp.Compile(fmt.Sprintf("(?:a=)?%s\\.(%s|%s|%s)\\(a,(\\d+)\\)", regexp.QuoteMeta(string(obj)), regexp.QuoteMeta(reverseKey), regexp.QuoteMeta(spliceKey), regexp.QuoteMeta(swapKey)))
	if err != nil {
		return nil, err
	}

	var ops []DecipherOperation
	for _, s := range regex.FindAllSubmatch(funcBody, -1) {
		switch string(s[1]) {
		case reverseKey:
			ops = append(ops, reverseFunc)
		case swapKey:
			arg, _ := strconv.Atoi(string(s[2]))
			ops = append(ops, newSwapFunc(arg))
		case spliceKey:
			arg, _ := strconv.Atoi(string(s[2]))
			ops = append(ops, newSpliceFunc(arg))
		}
	}
	return ops, nil
}
