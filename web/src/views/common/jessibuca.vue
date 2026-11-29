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
    this._isDestroyed = true
    clearTimeout(this._sizeWaitTimer)
    this._sizeWaitTimer = null
    this._pendingPlayUrl = null
    this.clearFirstFrameWatchdog()
    this.stopStallWatchdog()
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
      // 缓冲参数：回退到基线 0.2s（毫秒换算后 200ms）。
      // 之前有人改成 1.5s + 新增 videoBufferDelay 1.8s，结果播放器连 HTTP 流都不发
      // （ZLM readerCount 恒 0、12s 看门狗超时、黑屏）——疑似这两参数导致 MSE 初始化失败。
      // 先回到能用的小缓冲基线，确认恢复后如需抗抖动再单独灰度验证。
      const options = {
        container: this.$refs.container,
        videoBuffer: isFlv ? 0.2 : 0,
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
        // 真正出画：清掉"首帧看门狗"并重置自愈计数（说明这次起播是成功的）
        this.clearFirstFrameWatchdog()
        this._healCount = 0
        this._lastFrameAt = Date.now()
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
        this._lastFrameAt = Date.now()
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
      // 缓冲修剪暂关闭：疑似它在 currentTime 6~9s 首次删缓冲（含 init/GOP）导致
      // “放七八秒卡住”。先停掉验证是否由此引起，确认后再做安全版本。
      // this.startBufferTrim(jessibuca)
      this.startStallWatchdog()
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
    /* ---------------- 起播自愈看门狗 ----------------
     * 背景：GB28181 推流起流偏慢，jessibuca 在 play() 的那一刻只发起一次拉流；
     * 若这次连接恰好连到"尚未出帧/正在启动"的流，或首发连接失败，它不会自动
     * 重试——后续流恢复正常也不渲染，必须手动点刷新（=再 play 一次）才出画。
     * 这里补两只看门狗，把"手动刷新"变成自动：
     *   1) 首帧看门狗：起播后 FIRST_FRAME_MS 内没收到 play（没出画）→ 硬重连。
     *   2) 卡死看门狗：已在播但 STALL_MS 内没有任何新帧（timeUpdate）→ 硬重连。
     * 硬重连 = 销毁旧实例 + 用同一地址重新 play（等价于用户刷新），带次数上限与退避。
     */
    startFirstFrameWatchdog() {
      this.clearFirstFrameWatchdog()
      this._firstFrameTimer = setTimeout(() => {
        this._firstFrameTimer = null
        if (this.playing) return // 已出画，交给卡死看门狗
        this.healReconnect('first-frame-timeout')
      }, 8000)
    },
    clearFirstFrameWatchdog() {
      if (this._firstFrameTimer) {
        clearTimeout(this._firstFrameTimer)
        this._firstFrameTimer = null
      }
    },
    startStallWatchdog() {
      this.stopStallWatchdog()
      this._stallTimer = setInterval(() => {
        if (!this.playing) return
        const last = this._lastFrameAt || 0
        if (last && Date.now() - last > 15000) {
          this.healReconnect('stall')
        }
      }, 4000)
    },
    stopStallWatchdog() {
      if (this._stallTimer) {
        clearInterval(this._stallTimer)
        this._stallTimer = null
      }
    },
    healReconnect(reason) {
      const url = this._healUrl || this.localVideoUrl
      if (!url) return
      this._healCount = (this._healCount || 0) + 1
      const MAX_HEAL = 6
      if (this._healCount > MAX_HEAL) {
        console.warn('[Jessibuca] 自愈重连达上限(' + MAX_HEAL + ')，放弃：' + reason)
        return
      }
      // 前几次快速重连（吸收起流慢的瞬态），后面逐步退避避免狂拉
      const delay = this._healCount <= 3 ? 400 : 1500
      console.warn('[Jessibuca] 起播失败(' + reason + ')，自动重连 #' + this._healCount + '，' + delay + 'ms 后重试')
      this.clearFirstFrameWatchdog()
      this.playing = false
      try {
        if (jessibucaPlayer[this._uid]) {
          jessibucaPlayer[this._uid].destroy()
        }
      } catch (e) { /* ignore */ }
      jessibucaPlayer[this._uid] = null
      const myToken = this._playToken || 0
      setTimeout(() => {
        // 期间如果组件已销毁 / 用户已停止/暂停(token 变) / 切了别的地址，就别再重连
        if (this._isDestroyed) return
        if (myToken !== (this._playToken || 0)) return
        if ((this._healUrl || this.localVideoUrl) !== url) return
        this.play(url)
      }, delay)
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
      // 记录本次要起播的地址；地址变了就重置自愈计数（新一轮起播重新计数）
      this._healUrl = url
      if (this._lastPlayUrl !== url) {
        this._healCount = 0
        this._lastPlayUrl = url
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
        // 起播后启动"首帧看门狗"：GB 推流慢或首发连接偶发失败时，jessibuca 只会连
        // 这一次、错过就黑屏不再重试（用户手动刷新=再 play 一次才好）。这里若在
        // FIRST_FRAME_MS 内没收到 play 事件（=没出画），自动硬重连，替用户"刷新"。
        this.startFirstFrameWatchdog()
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
      this._playToken = (this._playToken || 0) + 1
      if (jessibucaPlayer[this._uid]) {
        jessibucaPlayer[this._uid].pause()
      }
      this.clearFirstFrameWatchdog()
      this.playing = false
      this.err = ''
      this.performance = ''
    },
    stop: function() {
      // 主动停止：取消自愈看门狗（token 自增让待触发的重连失效），避免用户已停看却又被自动拉起
      this._playToken = (this._playToken || 0) + 1
      this.clearFirstFrameWatchdog()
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
      this.clearFirstFrameWatchdog()
      this.stopStallWatchdog()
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
