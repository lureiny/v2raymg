package ping

import (
	"context"
	"math"
	"sync"
	"sync/atomic"

	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

const (
	maxDelayNum        = 100
	invalidDelay       = -1
	invalidResult      = -1
	pingResultChanSize = 1000
)

type PingResult struct {
	Geo         string // location
	ISP         string // provider
	PingIp      string // dst to ping
	PingChecker string // ping checker name
	delayList   [maxDelayNum]float64
	delayIndex  int64

	mutex sync.RWMutex
}

func NewPingResult(geo, isp, pingIp, pingChecker string) *PingResult {
	return &PingResult{
		Geo:         geo,
		ISP:         isp,
		PingIp:      pingIp,
		PingChecker: pingChecker,
		delayList:   [maxDelayNum]float64{},
		delayIndex:  0,
	}
}

// Update
// delay = -1 mean has not get result
// delay = -2 mean loss
func (r *PingResult) Update(delay float64) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.delayList[r.delayIndex%maxDelayNum] = delay
	r.delayIndex++
}

func (r *PingResult) GetAvg() float64 {
	return r.loopReadData(calculateAvg)
}

func (r *PingResult) GetMax() float64 {
	return r.loopReadData(findMax)
}

func (r *PingResult) GetMin() float64 {
	return r.loopReadData(findMin)
}

func (r *PingResult) GetStDev() float64 {
	return r.loopReadData(calculateStDev)
}

func (r *PingResult) GetLoss() float64 {
	return r.loopReadData(calculateLoss)
}

func (r *PingResult) GetLatestDelay() float64 {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	if r.delayIndex <= 0 {
		return invalidDelay
	}
	return r.delayList[(r.delayIndex-1)%maxDelayNum]
}

func (r *PingResult) ConvertToProtoPingResult() *proto.PingResult {
	r.mutex.RLock()
	defer r.mutex.RUnlock()

	var data []float64
	if r.delayIndex >= maxDelayNum {
		data = r.delayList[:]
	} else {
		data = r.delayList[:r.delayIndex]
	}

	latest := float64(invalidDelay)
	if r.delayIndex > 0 {
		latest = r.delayList[(r.delayIndex-1)%maxDelayNum]
	}

	return &proto.PingResult{
		Geo:         r.Geo,
		Isp:         r.ISP,
		PingIp:      r.PingIp,
		PingChecker: r.PingChecker,
		MaxDelay:    float32(findMax(data)),
		MinDelay:    float32(findMin(data)),
		AvgDelay:    float32(calculateAvg(data)),
		StDevDelay:  float32(calculateStDev(data)),
		Loss:        float32(calculateLoss(data)),
		LatestDelay: float32(latest),
	}
}

func (r *PingResult) Copy() *PingResult {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	newPingResult := NewPingResult(r.Geo, r.ISP, r.PingIp, r.PingChecker)
	newPingResult.delayList = r.delayList
	newPingResult.delayIndex = r.delayIndex
	return newPingResult
}

func (r *PingResult) GetIndex() int64 {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	return r.delayIndex
}

type dataOperation func([]float64) float64

func (r *PingResult) loopReadData(fn dataOperation) float64 {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	if r.delayIndex >= maxDelayNum {
		return fn(r.delayList[:])
	} else {
		return fn(r.delayList[:r.delayIndex])
	}
}

func calculateAvg(data []float64) float64 {
	sum := float64(0)
	num := 0
	for _, value := range data {
		if value > 0 {
			sum += value
			num += 1
		}
	}
	if num == 0 {
		return invalidResult
	}
	return float64(sum) / float64(num)
}

func findMax(data []float64) float64 {
	max := float64(-1)
	for _, value := range data {
		if value > 0 {
			max = math.Max(max, value)
		}
	}
	return max
}

func findMin(data []float64) float64 {
	min := math.MaxFloat64
	found := false
	for _, value := range data {
		if value > 0 {
			min = math.Min(min, value)
			found = true
		}
	}
	if !found {
		return 0
	}
	return min
}

func calculateStDev(data []float64) float64 {
	avg := calculateAvg(data)
	var sumSquaredDiff float64
	num := 0
	for _, value := range data {
		if value > 0 {
			diff := value - avg
			sumSquaredDiff += diff * diff
			num += 1
		}
	}
	if num == 0 {
		return invalidResult
	}
	return math.Sqrt(sumSquaredDiff / float64(num))
}

func calculateLoss(data []float64) float64 {
	lossNum := 0
	validNum := 0
	for _, value := range data {
		if value == invalidDelay {
			continue
		}
		if value == -2 {
			lossNum++
		}
		validNum++
	}
	if validNum == 0 {
		return invalidResult
	}
	return float64(lossNum) / float64(validNum) * 100
}

type PingChecker interface {
	Init(opts ...OptionFunc)
	Start()
	Stop()
	IsRunning() bool
	GetChan() <-chan *PingResult
	Name() string
	GetContext() context.Context
}

type basePingChecker struct {
	resultChan chan *PingResult
	cancel     context.CancelFunc
	ctx        context.Context
	isRunning  atomic.Bool
}

func newBasePingChecker() *basePingChecker {
	bpc := &basePingChecker{}
	bpc.resultChan = make(chan *PingResult, pingResultChanSize)
	bpc.ctx, bpc.cancel = context.WithCancel(context.Background())
	bpc.isRunning.Store(false)
	return bpc
}

func (bpc *basePingChecker) Stop() {
	if bpc.cancel != nil && bpc.isRunning.Load() {
		bpc.cancel()
		bpc.isRunning.Store(false)
	}
}

func (bpc *basePingChecker) IsRunning() bool {
	return bpc.isRunning.Load()
}

func (bpc *basePingChecker) GetChan() <-chan *PingResult {
	return bpc.resultChan
}

func (bpc *basePingChecker) GetContext() context.Context {
	return bpc.ctx
}
