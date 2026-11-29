<template>
    <div
      ref="container"
      class="jessibuca-container"
      style="width:100%; height: 100%; background-color: #000000;margin:0 auto;position: relative;"
      @dblclick="fullscreenSwich"
      @mouseenter="showBar = true" @mouseleave="showBar = false"
      @click="onUserGestureUnlockAudio"
    >
      <div id="buttonsBox" class="buttons-box" v-if="showButton === undefined || showButton" :style="{ opacity: showBar ? 1 : 0, pointerEvents: showBar ? 'auto' : 'none' }">
        <div class="buttons-box-left">
          <i v-if="!playing" class="iconfont icon-play jessibuca-btn" @click.stop="playBtnClick" />
          <i v-if="playing" class="iconfont icon-pause jessibuca-btn" @click.stop="pause" />
          <i class="iconfont icon-stop jessibuca-btn" @click.stop="stop" />
        </div>
        <div class="buttons-box-right">
          <span class="jessibuca-btn">{{ kBps }} kb/s</span>
          <i
            class="iconfont icon-camera1196054easyiconnet jessibuca-btn"
            style="font-size: 1rem !important"
            @click.stop="screenshot"
          />
          <i class="iconfont icon-shuaxin11 jessibuca-btn" @click.stop="playBtnClick" />
          <i v-if="!fullscreen" class="iconfont icon-weibiaoti10 jessibuca-btn" @click.stop="fullscreenSwich" />
          <i v-if="fullscreen" class="iconfont icon-weibiaoti11 jessibuca-btn" @click.stop="fullscreenSwich" />
        </div>
      </div>
    </div>
</template>

<script>
const jessibucaPlayer = {}
import dragZoom from '../../mixins/dragZoom'
export default {
  name: 'Jessibuca',
  mixins: [dragZoom],
  props: ['videoUrl', 'error', 'hasAudio', 'height', 'showButton'],
  data() {
    return {
      playing: false,
      isNotMute: true,
      quieting: false,
      fullscreen: false,
      loaded: false, // mute
      speed: 0,
      performance: '', // 工作情况
      kBps: 0,
      btnDom: null,
      videoInfo: null,
      volume: 1,
      playerTime: 0,
      rotate: 0,
      vod: true, // 点播
      forceNoOffscreen: false,
      localVideoUrl: this.videoUrl,
      showBar: true,
      // 自动重连计数：heartTimeout / loadingTimeout 触发内部重播时 +1。
      // 这个数字只用于排障（卡顿是否来自播放器自身重连），不参与业务逻辑。
      autoReplayCount: 0
    }
  },
  created() {
    this.btnDom = document.getElementById('buttonsBox')
  },
  mounted() {},
  destroyed() {
    clearTimeout(this._sizeWaitTimer)
    this._sizeWaitTimer = null
    this._pendingPlayUrl = null
    this.stopBufferTrim()
    if (jessibucaPlayer[this._uid]) {
      jessibucaPlayer[this._uid].videoPTS = 0
      jessibucaPlayer[this._uid].destroy()
    }
    jessibucaPlayer[this._uid] = null
    this.playing = false
    this.loaded = false
    this.performance = ''
    this.playerTime = 0
  },
  methods: {
    isLiveFlvUrl(url) {
      return !!url && /\.flv(\?|$|#)/i.test(url)
    },
    isWsFlvUrl(url) {
      return !!url && /^wss?:\/\//i.test(url) && this.isLiveFlvUrl(url)
    },
    create(url) {
      if (!this.$refs.container) {
        console.warn('Jessibuca -> container not ready')
        return
      }
      if (jessibucaPlayer[this._uid]) {
        jessibucaPlayer[this._uid].destroy()
      }
      if (this.$refs.container.dataset['jessibuca']) {
        this.$refs.container.dataset['jessibuca'] = undefined
      }

      if (this.$refs.container.getAttribute('data-jessibuca')) {
        this.$refs.container.removeAttribute('data-jessibuca')
      }
      const isFlv = this.isLiveFlvUrl(url)
      const isWsFlv = this.isWsFlvUrl(url)
      // 网页端统一屏蔽音频：不解码音轨、始终静音。音频只在 Qt 客户端播放。
      //
      // 直播缓冲说明（这里的踩坑值得记下来）：
      // jessibuca 的 videoBuffer / videoBufferDelay 参数按「秒」传入，内部再 ×1000
      // 转成毫秒（默认 1 / 1，即 1000ms）。注意构造时是先比较 videoBuffer >=
      // heartTimeout 再换算，所以这里只能写秒，不能写 1500。
      //
      // 之前在 FLV 分支写 0.2，本意是「200ms 低延迟」，实际得到 200ms 缓冲窗口：
      // 国标流到平台要经过 RTP/PS 解复用再转 FLV，帧间隔本身就有 60~70ms 抖动，
      // 200ms 之外再加一次调度抖动，MSE 就会频繁判定落后、丢帧乃至停播重连，
      // 表现正是「时不时卡一下、黑一下」。直播给 1.5s 缓冲、1.8s 允许延迟，
      // 让缓冲吸收抖动；对监看场景这 1.5 秒延迟换来的是画面连续。
      const options = {
        container: this.$refs.container,
        videoBuffer: isFlv ? 1.5 : 0,
        videoBufferDelay: isFlv ? 1.8 : 0,
        isResize: true,
        // WS-FLV 走 wasm 解码；HTTP-FLV 走 MSE（纯视频，不含音频）
        useMSE: isFlv && !isWsFlv,
        useWCS: false,
        text: '',
        controlAutoHide: false,
        debug: url.indexOf('jessibucaDebug=1') >= 0,
        hotKey: true,
        decoder: '/static/js/jessibuca/decoder.js',
        timeout: 15,
        recordType: 'mp4',
        isFlv: isFlv,
        vod: !isFlv,
        forceNoOffscreen: true,
        hasAudio: false,
        isNotMute: false,
        // 心跳：超过这个秒数没有新画面就判定卡死并自动重播。
        // 保留 10s：配合上面 1.5s 大缓冲已能吸收抖动，过短（5s）会在关键帧间隔/
        // 短暂抖动时误判卡死而自动重播，表现为画面“黑一下又回来”；10s 更稳。
        heartTimeout: 10,
        heartTimeoutReplay: true,
        heartTimeoutReplayTimes: 3,
        hiddenAutoPause: false,
        isFullResize: false,
        keepScreenOn: true,
        loadingText: '请稍等, 视频加载中......',
        loadingTimeout: 15,
        loadingTimeoutReplay: true,
        loadingTimeoutReplayTimes: 2,
        openWebglAlignment: false,
        operateBtns: {
          fullscreen: false,
          screenshot: false,
          play: false,
          audio: false,
          recorder: false
        },
        showBandwidth: false,
        supportDblclickFullscreen: false,
        useWebFullSreen: true,
        wasmDecodeErrorReplay: true,
        wcsUseVideoRendcer: true
      }
      jessibucaPlayer[this._uid] = new window.Jessibuca(options)

      const jessibuca = jessibucaPlayer[this._uid]
      jessibuca.on('pause', () => {
        this.playing = false
        this.$emit('playStatusChange', false)
      })
      jessibuca.on('play', () => {
        this.playing = true
        this.loaded = true
        this.quieting = jessibuca.quieting
        this.$emit('playStatusChange', true)
        // 浏览器自动播放策略常强制静音；对齐 H265web setVoice(1.0)
        this.ensureAudioOn()
      })
      jessibuca.on('fullscreen', (msg) => {
        this.fullscreen = msg
      })
      jessibuca.on('mute', (msg) => {
        this.isNotMute = !msg
      })
      jessibuca.on('performance', (performance) => {
        let show = '卡顿'
        if (performance === 2) {
          show = '非常流畅'
        } else if (performance === 1) {
          show = '流畅'
        }
        this.performance = show
      })
      jessibuca.on('kBps', (kBps) => {
        this.kBps = Math.round(kBps)
      })
      jessibuca.on('videoInfo', () => {})
      jessibuca.on('audioInfo', () => {})
      jessibuca.on('error', (msg) => {
        console.warn('Jessibuca error:', msg)
      })
      jessibuca.on('timeout', () => {})
      jessibuca.on('loadingTimeout', () => {})
      jessibuca.on('delayTimeout', () => {})
      jessibuca.on('playToRenderTimes', () => {})
      jessibuca.on('timeUpdate', (videoPTS) => {
        if (jessibuca.videoPTS) {
          this.playerTime += (videoPTS - jessibuca.videoPTS)
          this.$emit('playTimeChange', this.playerTime)
        }
        jessibuca.videoPTS = videoPTS
      })
      // delayTimeout = 播放器自己的心跳判定（默认 heartTimeout 秒内没有渲染新帧）。
      // 走到这里说明已经卡住了，jessibuca 会自动重播；把次数记下来便于排障。
      jessibuca.on('delayTimeout', () => {
        this.autoReplayCount += 1
        console.warn('[Jessibuca] delay timeout, auto replay #' + this.autoReplayCount)
      })
      jessibuca.on('loadingTimeout', () => {
        this.autoReplayCount += 1
        console.warn('[Jessibuca] loading timeout, auto replay #' + this.autoReplayCount)
      })
      this.startBufferTrim(jessibuca)
    },
    /**
     * MSE 直播缓冲修剪。
     *
     * jessibuca 自己的 MSE 路径只在 buffered.length > 1 时清缓冲，而它只挂了
     * 一个 SourceBuffer（video/mp4），正常情况下永远只有一段，于是缓冲只增不减：
     * 播得越久累积越多，一旦浏览器把 SourceBuffer 判满就直接停播重连——这正好
     * 解释了「刚打开还稳，播一阵就卡」。
     *
     * 这里每 3 秒把「当前播放位置之前 5 秒」的部分移除，既不会削到待播数据，
     * 又能把内存占用钉在一个常数上。只在 MSE 下生效，wasm/点播不受影响。
     */
    startBufferTrim(player) {
      this.stopBufferTrim()
      const video = player && player.player && player.player.video && player.player.video.$videoElement
      if (!video || !video.buffered || typeof video.buffered.start !== 'function') {
        return
      }
      this._bufferTrimTimer = setInterval(() => {
        try {
          const buf = video.buffered
          if (!buf.length || video.currentTime < 6) return
          const keepFrom = video.currentTime - 5
          if (keepFrom > buf.start(0) + 0.5) {
            video.buffered.length && player.player.mseDecoder &&
              player.player.mseDecoder.removeBuffer &&
              player.player.mseDecoder.removeBuffer(buf.start(0), keepFrom)
          }
        } catch (e) { /* 修剪失败不影响播放 */ }
      }, 3000)
    },
    stopBufferTrim() {
      if (this._bufferTrimTimer) {
        clearInterval(this._bufferTrimTimer)
        this._bufferTrimTimer = null
      }
    },
    ensureAudioOn() {
      // 网页端统一屏蔽音频，此处不再尝试取消静音。
      this.isNotMute = false
    },
    onUserGestureUnlockAudio() {
      this.ensureAudioOn()
    },
    playBtnClick: function() {
      this.ensureAudioOn()
      this.play(this.videoUrl)
    },
    play: function(url) {
      if (!url) {
        console.warn('Jessibuca -> invalid url, skip play')
        return
      }
      // 分屏首次挂载时容器常为 0x0，Jessibuca 会黑屏；等有尺寸再初始化
      const container = this.$refs.container
      if (container && (container.clientWidth < 2 || container.clientHeight < 2)) {
        this._pendingPlayUrl = url
        this._sizeWaitTries = (this._sizeWaitTries || 0) + 1
        if (this._sizeWaitTries > 40) {
          console.warn('Jessibuca -> container still 0-size, play anyway')
          this._sizeWaitTries = 0
        } else {
          clearTimeout(this._sizeWaitTimer)
          this._sizeWaitTimer = setTimeout(() => {
            this.play(this._pendingPlayUrl || url)
          }, 50)
          return
        }
      }
      this._sizeWaitTries = 0
      this._pendingPlayUrl = null

      if (this.playing) {
        this.stop()
      }
      this.localVideoUrl = url
      const isFlv = this.isLiveFlvUrl(url)
      const existing = jessibucaPlayer[this._uid]
      if (existing && existing._zmsIsFlv !== isFlv) {
        existing.destroy()
        jessibucaPlayer[this._uid] = null
      }
      if (!jessibucaPlayer[this._uid]) {
        this.create(url)
        if (!jessibucaPlayer[this._uid]) {
          return
        }
        jessibucaPlayer[this._uid]._zmsIsFlv = isFlv
      }
      let started = false
      const start = () => {
        if (started) return
        const p = jessibucaPlayer[this._uid]
        if (!p) return
        started = true
        const ret = p.play(url)
        // 布局稳定后再 resize，避免首帧画布尺寸为 0
        this.$nextTick(() => {
          try {
            if (typeof p.resize === 'function') p.resize()
          } catch (e) { /* ignore */ }
        })
        if (ret && typeof ret.then === 'function') {
          ret.then(() => this.ensureAudioOn()).catch(() => this.ensureAudioOn())
        } else {
          this.$nextTick(() => this.ensureAudioOn())
        }
      }
      const player = jessibucaPlayer[this._uid]
      if (typeof player.hasLoaded === 'function' && player.hasLoaded()) {
        start()
      } else {
        // decoder 缓存命中时 load 可能在 on() 之前已触发，加兜底避免首播卡住
        player.on('load', start)
        setTimeout(() => {
          if (!started) start()
        }, 120)
      }
    },
    pause: function() {
      if (jessibucaPlayer[this._uid]) {
        jessibucaPlayer[this._uid].pause()
      }
      this.playing = false
      this.err = ''
      this.performance = ''
    },
    stop: function() {
      if (jessibucaPlayer[this._uid]) {
        jessibucaPlayer[this._uid].pause()
        jessibucaPlayer[this._uid].clearView()
      }
      this.playing = false
      this.err = ''
      this.performance = ''
    },
    screenshot: function() {
      if (jessibucaPlayer[this._uid]) {
        jessibucaPlayer[this._uid].screenshot()
      }
    },
    mute: function() {
      if (jessibucaPlayer[this._uid]) {
        jessibucaPlayer[this._uid].mute()
      }
      this.isNotMute = false
    },
    cancelMute: function() {
      this.ensureAudioOn()
    },
    destroy: function() {
      if (jessibucaPlayer[this._uid]) {
        jessibucaPlayer[this._uid].destroy()
      }
      this.stopBufferTrim()
      // if (document.getElementById('buttonsBox') === null && (typeof this.showButton === 'undefined' || this.showButton)) {
      //   this.$refs.container.appendChild(this.btnDom)
      // }
      jessibucaPlayer[this._uid] = null
      this.playing = false
      this.err = ''
      this.performance = ''
    },
    fullscreenSwich: function() {
      const isFull = this.isFullscreen()
      jessibucaPlayer[this._uid].setFullscreen(!isFull)
      this.fullscreen = !isFull
    },
    isFullscreen: function() {
      return document.fullscreenElement ||
        document.msFullscreenElement ||
        document.mozFullScreenElement ||
        document.webkitFullscreenElement || false
    },
    setPlaybackRate: function() {

    },
    resize(width, height) {
      if (jessibucaPlayer[this._uid]) {
        jessibucaPlayer[this._uid].resize()
      }
    },
    getVideoElement() {
      return this.$refs.container.querySelector('canvas')
    },
    getVideoRect() {
      const container = this.$refs.container
      const canvas = this.getVideoElement()
      return canvas ? canvas.getBoundingClientRect() : container.getBoundingClientRect()
    }
  }
}
</script>

<style>
.jessibuca-container {
  position: relative;
}
.jessibuca-unmute-tip {
  position: absolute;
  left: 50%;
  top: 50%;
  transform: translate(-50%, -50%);
  z-index: 12;
  padding: 8px 14px;
  border-radius: 4px;
  background: rgba(0, 0, 0, 0.65);
  color: #fff;
  font-size: 13px;
  cursor: pointer;
  user-select: none;
  border: 1px solid rgba(255, 255, 255, 0.25);
}
.jessibuca-unmute-tip:hover {
  background: rgba(61, 139, 253, 0.85);
}
.buttons-box {
  width: 100%;
  height: 28px;
  background-color: rgba(43, 51, 63, 0.7);
  position: absolute;
  transition: opacity 0.3s ease;
  display: flex;
  left: 0;
  bottom: 0;
  user-select: none;
  z-index: 10;
}

.jessibuca-btn {
  width: 20px;
  color: rgb(255, 255, 255);
  line-height: 27px;
  margin: 0px 20px;
  padding: 0px 2px;
  cursor: pointer;
  text-align: center;
  font-size: 0.8rem !important;
}

.buttons-box-right {
  position: absolute;
  right: 0;
}
</style>
