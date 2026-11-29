<template>
  <div id="live" class="live-container">
    <div v-loading="loading" class="live-content" :class="{ 'sidebar-collapsed': !sidebarVisible }" element-loading-text="拼命加载中">
      <div class="device-tree-container-box" :class="{ 'device-tree-hidden': !sidebarVisible }">
        <DeviceTree
          :context-menu-event="contextMenuEvent"
          :draggable="true"
          @clickEvent="clickEvent"
          @treeDragStart="onTreeDragStart"
          @treeDragEnd="onTreeDragEnd"
        />
      </div>
      <div class="video-container">
        <div class="control-bar">
          <div class="split-controls">
            <i :class="['btn', 'sidebar-toggle', sidebarVisible ? 'el-icon-s-fold' : 'el-icon-s-unfold']" title="切换侧边栏" @click="toggleSidebar" />
            <span class="divider" />
            分屏:
            <i class="iconfont icon-a-mti-1fenpingshi btn" :class="{active:spiltIndex === 0}" @click="spiltIndex=0" />
            <i class="iconfont icon-a-mti-4fenpingshi btn" :class="{active: spiltIndex === 1}" @click="spiltIndex=1" />
            <i class="iconfont icon-a-mti-6fenpingshi btn" :class="{active: spiltIndex === 2}" @click="spiltIndex=2" />
            <i class="iconfont icon-a-mti-9fenpingshi btn" :class="{active: spiltIndex === 3}" @click="spiltIndex=3" />
          </div>
          <div class="global-player-control">
            <span
              class="close-all-btn"
              title="关闭全部窗格并断流"
              @click="closeAllTiles"
            >
              <i class="el-icon-close" /> 全部关闭
            </span>
          </div>
          <div class="fullscreen-control">
            <i class="el-icon-full-screen btn" @click="fullScreen()" />
            <i class="iconfont icon-PTZ btn" title="云台控制" @click="togglePtzPanel" />
          </div>
        </div>
        <div class="player-container">
          <div
            ref="playBox"
            class="play-grid"
            :style="liveStyle"
          >
            <div
              v-for="i in layout[spiltIndex].spilt"
              :key="i"
              class="play-box"
              :class="getPlayerClass(spiltIndex, i)"
              @click="playerIdx = (i-1)"
              @dragover.prevent
              @drop.prevent.stop="onTileDrop(i - 1, $event)"
            >
              <PlayerTabs
                v-if="streamInfo[i-1]"
                :ref="'playerTabs' + i"
                :show-tab="false"
                :show-button="false"
                :show-control-bar="true"
                @playStatusChange="onPlayerPlayStatus(i - 1, $event)"
              />
              <!-- 单窗格关闭：悬停浮现（对齐 CS 客户端操作习惯） -->
              <div
                v-if="streamInfo[i-1]"
                class="tile-close"
                title="关闭该窗格"
                @click.stop="closeTile(i - 1)"
              >
                <i class="el-icon-close" />
              </div>
              <div
                v-if="isPulling(i - 1)"
                class="pull-countdown"
                :class="{ 'is-fading': pullFading[i - 1] }"
                aria-live="polite"
              >
                <div
                  class="pull-countdown-num"
                  :key="'cd-' + (i - 1) + '-' + pullCountdown[i - 1] + '-' + pullCycle[i - 1]"
                >
                  {{ pullCountdown[i - 1] }}
                </div>
              </div>
              <div v-else-if="!streamInfo[i-1]" class="no-signal">
                <div class="no-signal-icon" aria-hidden="true">
                  <svg viewBox="0 0 48 48" width="36" height="36">
                    <rect x="8" y="12" width="32" height="24" rx="4" fill="none" stroke="currentColor" stroke-width="2"/>
                    <path d="M20 20l10 6-10 6V20z" fill="currentColor" opacity="0.55"/>
                    <path d="M14 38h20" stroke="currentColor" stroke-width="2" stroke-linecap="round" opacity="0.35"/>
                  </svg>
                </div>
                <div class="no-signal-title">{{ videoTip[i-1] ? videoTip[i-1] : '无信号' }}</div>
              </div>
            </div>
          </div>
        </div>
      </div>
      <div v-if="ptzVisible" class="ptz-panel">
        <div class="ptz-panel-header">
          <span>云台控制</span>
          <i class="el-icon-close" @click="ptzVisible = false" />
        </div>
        <div class="ptz-panel-body">
          <template v-if="currentChannelId">
            <div class="ptz-preset-section">
              <div class="section-title">预置位</div>
              <LivePtzPreset :resource-id="String(currentChannelId)" />
            </div>
            <div class="ptz-control-section">
              <div class="section-title">方向控制</div>
              <channelPtzPanel :resource-id="String(currentChannelId)" @drag-zoom-start="handleDragZoom" />
            </div>
          </template>
          <div v-else class="ptz-empty-tip">请先在左侧选择通道</div>
        </div>
      </div>
    </div>
  </div>
</template>
<script>

import PlayerTabs from '../common/playerTabs.vue'
import { startResourceLive, stopResourceLive, resourceCommand } from '@/api/asset'
import DeviceTree from '../common/DeviceTree.vue'
import channelPtzPanel from '../channel/common/channelPtzPanel.vue'
import LivePtzPreset from './LivePtzPreset.vue'
import screenFull from 'screenfull'

export default {
  name: 'Live',
  components: {
    PlayerTabs, DeviceTree, channelPtzPanel, LivePtzPreset
  },

  data() {
    return {
      streamInfo: [null],
      videoTip: [''],
      tileChannel: [],   // 每个窗格正在播放的通道 resourceId（用于单格关闭时断流）
      pullLoading: [],
      pullCountdown: [],
      pullCycle: [],
      pullFading: [],
      sidebarVisible: true, // 侧边栏
      ptzVisible: false, // 云台面板
      currentChannelId: null, // 当前选中通道
      spiltIndex: 2, // 分屏
      playerIdx: 0, // 激活播放器

      updateLooper: 0, // 数据刷新轮训标志
      count: 15,
      total: 0,

      // channel
      loading: false,
      layout: [
        {
          spilt: 1,
          columns: '1fr',
          rows: '1fr',
          style: function() {}
        },
        {
          spilt: 4,
          columns: '1fr 1fr',
          rows: '1fr 1fr',
          style: function() {}
        },
        {
          spilt: 6,
          columns: '1fr 1fr 1fr',
          rows: '1fr 1fr 1fr',
          style: function(index) {
            console.log(index)
            if (index === 0) {
              return {
                gridColumn: ' 1 / span 2',
                gridRow: ' 1 / span 2'
              }
            }
          }

        },
        {
          spilt: 9,
          columns: '1fr 1fr 1fr',
          rows: '1fr 1fr 1fr',
          style: function() {}
        }
      ]
    }
  },

  computed: {
    liveStyle() {
      return {
        display: 'grid',
        gridTemplateColumns: this.layout[this.spiltIndex].columns,
        gridTemplateRows: this.layout[this.spiltIndex].rows,
        gap: '10px',
        backgroundColor: 'transparent'
      }
    }
  },
  watch: {
    spiltIndex(newValue) {
      console.log('切换画幅;' + newValue)
      const that = this
      for (let i = 1; i <= this.layout[newValue].spilt; i++) {
        if (!that.$refs['playerTabs' + i]) {
          continue
        }
        this.$nextTick(() => {
          const ref = that.$refs['playerTabs' + i]
          const instance = ref instanceof Array ? ref[0] : ref
          if (instance && instance.resize) {
            instance.resize()
          }
        })
      }
      window.localStorage.setItem('split', newValue)
    },
    '$route.fullPath': 'checkPlayByParam'
  },
  mounted() {
    // Add window resize event listener to handle responsive behavior
    window.addEventListener('resize', this.handleResize)
    this.handleResize()
  },
  created() {
    const savedSplit = window.localStorage.getItem('split')
    if (savedSplit !== null && savedSplit !== '') {
      const n = parseInt(savedSplit, 10)
      if (!Number.isNaN(n) && n >= 0 && n < this.layout.length) {
        this.spiltIndex = n
      }
    }
    this.checkPlayByParam()
  },
  destroyed() {
    clearTimeout(this.updateLooper)
    this.clearAllPullCountdowns()
    // Remove event listener when component is destroyed
    window.removeEventListener('resize', this.handleResize)
  },
  methods: {
    startPullCountdown(idx) {
      this.stopPullCountdown(idx)
      this.$set(this.pullLoading, idx, true)
      this.$set(this.pullFading, idx, false)
      this.$set(this.pullCountdown, idx, 3)
      this.$set(this.pullCycle, idx, 0)
      if (!this._countdownTimers) this._countdownTimers = {}
      this._countdownTimers[idx] = setInterval(() => {
        if (!this.pullLoading[idx] || this.pullFading[idx]) return
        const cur = this.pullCountdown[idx]
        if (cur <= 1) {
          this.$set(this.pullCycle, idx, (this.pullCycle[idx] || 0) + 1)
          this.$set(this.pullCountdown, idx, 3)
        } else {
          this.$set(this.pullCountdown, idx, cur - 1)
        }
      }, 780)
    },
    stopPullCountdown(idx) {
      if (this._countdownTimers && this._countdownTimers[idx]) {
        clearInterval(this._countdownTimers[idx])
        this._countdownTimers[idx] = null
      }
      if (this._countdownWatchdogs && this._countdownWatchdogs[idx]) {
        clearTimeout(this._countdownWatchdogs[idx])
        this._countdownWatchdogs[idx] = null
      }
      if (this._fadeTimers && this._fadeTimers[idx]) {
        clearTimeout(this._fadeTimers[idx])
        this._fadeTimers[idx] = null
      }
      this.$set(this.pullLoading, idx, false)
      this.$set(this.pullFading, idx, false)
      this.$set(this.pullCountdown, idx, null)
    },
    /** 出画后淡出遮罩，避免瞬删露出播放器黑底一闪 */
    fadeOutPullCountdown(idx) {
      if (!this.pullLoading[idx] || this.pullFading[idx]) return
      if (this._countdownTimers && this._countdownTimers[idx]) {
        clearInterval(this._countdownTimers[idx])
        this._countdownTimers[idx] = null
      }
      if (this._countdownWatchdogs && this._countdownWatchdogs[idx]) {
        clearTimeout(this._countdownWatchdogs[idx])
        this._countdownWatchdogs[idx] = null
      }
      this.$set(this.pullFading, idx, true)
      if (!this._fadeTimers) this._fadeTimers = {}
      clearTimeout(this._fadeTimers[idx])
      this._fadeTimers[idx] = setTimeout(() => {
        this.stopPullCountdown(idx)
      }, 320)
    },
    isPulling(idx) {
      return !!this.pullLoading[idx]
    },
    onPlayerPlayStatus(idx, playing) {
      if (playing && this.pullLoading[idx]) {
        this.fadeOutPullCountdown(idx)
      }
    },
    clearAllPullCountdowns() {
      if (this._countdownTimers) {
        Object.keys(this._countdownTimers).forEach(k => {
          clearInterval(this._countdownTimers[k])
        })
      }
      if (this._countdownWatchdogs) {
        Object.keys(this._countdownWatchdogs).forEach(k => {
          clearTimeout(this._countdownWatchdogs[k])
        })
      }
      if (this._fadeTimers) {
        Object.keys(this._fadeTimers).forEach(k => {
          clearTimeout(this._fadeTimers[k])
        })
      }
      this._countdownTimers = {}
      this._countdownWatchdogs = {}
      this._fadeTimers = {}
      this.pullLoading = []
      this.pullCountdown = []
      this.pullCycle = []
      this.pullFading = []
    },
    toggleSidebar() {
      this.sidebarVisible = !this.sidebarVisible
      if (this.sidebarVisible) {
        this.ptzVisible = false
      }
    },
    handleDragZoom(direction) {
      const refName = 'playerTabs' + (this.playerIdx + 1)
      const ref = this.$refs[refName]
      if (!ref) return
      const instance = ref instanceof Array ? ref[0] : ref
      if (!instance || !instance.startDragZoom) return
      if (!this.currentChannelId) return
      instance.startDragZoom((params) => {
        // 拉框变倍走通用命令族（资源 id 单 ID，平台不解析参数语义）
        const cmd = direction === 'in' ? 'drag_zoom_in' : 'drag_zoom_out'
        const successMsg = direction === 'in' ? '拉框放大成功' : '拉框缩小成功'
        const failMsg = direction === 'in' ? '拉框放大失败' : '拉框缩小失败'
        resourceCommand(this.currentChannelId, cmd, params).then(() => {
          this.$message({ showClose: true, message: successMsg, type: 'success' })
        }).catch(() => {
          this.$message({ showClose: true, message: failMsg, type: 'error' })
        })
      })
    },
    togglePtzPanel() {
      this.ptzVisible = !this.ptzVisible
      if (this.ptzVisible) {
        this.sidebarVisible = false
      }
    },
    handleResize() {
      this.$forceUpdate()

      this.$nextTick(() => {
        for (let i = 0; i < this.layout[this.spiltIndex].spilt; i++) {
          const ref = this.$refs[`playerTabs${i + 1}`]
          if (ref) {
            const instance = ref instanceof Array ? ref[0] : ref
            instance.resize && instance.resize()
          }
        }
      })
    },
    clickEvent: function(channelId) {
      this.currentChannelId = channelId
      this.sendDevicePush(channelId)
    },
    getPlayerClass: function(splitIndex, i) {
      let classStr = 'play-box-' + splitIndex + '-' + i
      if (this.playerIdx === (i - 1)) {
        classStr += ' redborder'
      }
      return classStr
    },
    contextMenuEvent: function(device, event, data, isCatalog) {

    },
    // 通知设备上传媒体流
    sendDevicePush: function(channelId) {
      if (!channelId) return
      // 树节点双击会触发两次 click，防抖避免重复 openRtpServer / INVITE 打崩 ZMS
      const now = Date.now()
      if (this._playBusy || (this._lastPlayChannelId === channelId && now - (this._lastPlayAt || 0) < 800)) {
        console.warn('[live] ignore duplicate play', channelId)
        return
      }
      this._playBusy = true
      this._lastPlayChannelId = channelId
      this._lastPlayAt = now
      this.save(channelId)
      const idxTmp = this.playerIdx
      this.$set(this.tileChannel, idxTmp, channelId)
      this.$set(this.streamInfo, idxTmp, null)
      this.$set(this.videoTip, idxTmp, '')
      this.startPullCountdown(idxTmp)
      // 安防习惯：当前窗格已发起播放，选中态自动推进到下一个窗格（无空格则回绕）
      this.advanceActiveTile()
      // channelId 即通道 resourceId，走统一资源取流（GB/ONVIF/插件通用），
      // 旧的国标专用接口对非国标通道会报“通道编号不完整”。
      startResourceLive(channelId)
        .then(res => {
          const data = (res && res.data) || null
          if (!data) {
            this.stopPullCountdown(idxTmp)
            this.$set(this.videoTip, idxTmp, '播放失败: 未返回播放地址')
            return
          }
          // 接口很快返回，真正出画才停倒计时；先挂播放器在底层拉流
          this.setPlayStream(data.transcodeStream || data, idxTmp)
          // 兜底：部分播放器不抛 play 事件时，最多等 12s 后仍停表，避免永远挡画面
          if (!this._countdownWatchdogs) this._countdownWatchdogs = {}
          clearTimeout(this._countdownWatchdogs[idxTmp])
          this._countdownWatchdogs[idxTmp] = setTimeout(() => {
            if (this.pullLoading[idxTmp] && this.streamInfo[idxTmp]) {
              this.fadeOutPullCountdown(idxTmp)
            }
          }, 12000)
        })
        .catch(err => {
          this.stopPullCountdown(idxTmp)
          this.$set(this.videoTip, idxTmp, '播放失败: ' + ((err && err.message) || err))
        })
        .finally(() => {
          this.loading = false
          this._playBusy = false
        })
    },
    /** 选中态推进：优先推进到下一个「空窗格」，没有空格则顺序回绕 */
    advanceActiveTile() {
      const count = this.layout[this.spiltIndex].spilt
      if (count <= 1) {
        this.playerIdx = 0
        return
      }
      for (let step = 1; step <= count; step++) {
        const cand = (this.playerIdx + step) % count
        if (!this.streamInfo[cand]) {
          this.playerIdx = cand
          return
        }
      }
      // 全部在播：顺序回绕一格
      this.playerIdx = (this.playerIdx + 1) % count
    },
    /** 关闭单个窗格：停倒计时 → 断流（释放设备/端口）→ 清窗格 → 选中它 */
    closeTile(idx) {
      this.stopPullCountdown(idx)
      const channelId = this.tileChannel[idx]
      if (channelId) {
        // 断流失败不阻塞界面清理（流可能已被无人观看策略关掉）
        stopResourceLive(String(channelId)).catch(() => {})
        this.$set(this.tileChannel, idx, null)
      }
      const ref = this.$refs['playerTabs' + (idx + 1)]
      const instance = ref instanceof Array ? ref[0] : ref
      if (instance && instance.stop) {
        instance.stop()
      }
      this.$set(this.streamInfo, idx, null)
      this.$set(this.videoTip, idx, '')
      this.clear(idx)
      // 关掉后选中该空格，便于下一次点选；若全部已关，回到第一格
      this.playerIdx = idx
      const anyPlaying = (this.streamInfo || []).some(Boolean)
      if (!anyPlaying) {
        this.playerIdx = 0
        this.currentChannelId = null
      }
    },
    /** 全部关闭 */
    closeAllTiles() {
      const count = this.layout[this.spiltIndex].spilt
      for (let i = 0; i < count; i++) {
        if (this.streamInfo[i] || this.tileChannel[i]) {
          this.closeTile(i)
        }
      }
      this.playerIdx = 0
      this.currentChannelId = null
    },
    /* ---------- 通道拖拽上墙（树 → 窗格） ---------- */
    onTreeDragStart(nodeData) {
      this._dragChannelId = nodeData && nodeData.type === 1 ? nodeData.id : null
      this._dragHandled = false
    },
    onTreeDragEnd(nodeData, ev) {
      // 兜底：若 drop 没有落在窗格上（drop 事件未触发），按指针位置找窗格
      if (this._dragHandled || !this._dragChannelId || !ev) {
        this._dragChannelId = null
        return
      }
      const el = document.elementFromPoint(ev.clientX, ev.clientY)
      const box = el && el.closest ? el.closest('.play-box') : null
      if (box) {
        const grid = box.parentElement
        const boxes = grid ? Array.prototype.slice.call(grid.querySelectorAll(':scope > .play-box')) : []
        const idx = boxes.indexOf(box)
        if (idx >= 0) {
          this.playerIdx = idx
          this.currentChannelId = this._dragChannelId
          this.sendDevicePush(this._dragChannelId)
        }
      }
      this._dragChannelId = null
    },
    onTileDrop(idx) {
      const channelId = this._dragChannelId
      if (!channelId) return
      this._dragHandled = true
      this.playerIdx = idx
      this.currentChannelId = channelId
      this.sendDevicePush(channelId)
    },
    setPlayStream(streamInfo, idx) {
      this.$set(this.streamInfo, idx, streamInfo)
      // 等 PlayerTabs 挂载且格子有宽高后再播（Jessibuca 首播对 0 尺寸敏感）
      this.$nextTick(() => {
        this.$nextTick(() => {
          const refName = 'playerTabs' + (idx + 1)
          const ref = this.$refs[refName]
          if (!ref) return
          const instance = ref instanceof Array ? ref[0] : ref
          if (instance && instance.setStreamInfo) {
            instance.setStreamInfo(streamInfo)
          }
        })
      })
    },
    checkPlayByParam() {
      const query = this.$route.query
      if (query.channelId) {
        this.sendDevicePush(query.channelId)
      }
    },

    save(item) {
      const dataStr = window.localStorage.getItem('playData') || '[]'
      const data = JSON.parse(dataStr)
      data[this.playerIdx] = item
      window.localStorage.setItem('playData', JSON.stringify(data))
    },
    clear(idx) {
      const dataStr = window.localStorage.getItem('playData') || '[]'
      const data = JSON.parse(dataStr)
      data[idx - 1] = null
      console.log(data)
      window.localStorage.setItem('playData', JSON.stringify(data))
    },
    fullScreen: function() {
      if (screenFull.isEnabled) {
        screenFull.toggle(this.$refs.playBox)
      }
    }
  }
}
</script>
<style>
.live-container {
  height: calc(100vh - 124px);
  width: 100%;
}

.live-content {
  height: 100%;
  display: flex;
  flex-direction: row;
}

.device-tree-container-box {
  width: 406px;
  min-width: 250px;
  max-width: 400px;
  background-color: #ffffff;
  overflow: auto;
  resize: horizontal;
  transition: width 0.3s ease, min-width 0.3s ease;
}

.device-tree-hidden {
  width: 0 !important;
  min-width: 0 !important;
  overflow: hidden;
  resize: none;
}

@media (max-width: 768px) {
  .live-content {
    flex-direction: column;
  }

  .device-tree-container-box {
    width: 100%;
    max-width: 100%;
    height: 200px;
    min-height: 150px;
    max-height: 300px;
    resize: vertical;
  }
}

.video-container {
  flex: 1;
  display: flex;
  flex-direction: column;
  overflow: hidden;
  background: #F8F9FA;
}

.control-bar {
  height: 5vh;
  min-height: 44px;
  display: flex;
  justify-content: space-between;
  align-items: center;
  font-size: 15px;
  color: #3C4043;
  padding: 0 4px;
  background: #ffffff;
  border-bottom: 1px solid #E8EAED;
}

.split-controls {
  text-align: left;
  padding-left: 10px;
}

.fullscreen-control {
  text-align: right;
  padding-right: 10px;
}

.ptz-toggle-control {
  text-align: right;
  padding-right: 10px;
}

.ptz-toggle-control .btn.active {
  color: #1A73E8;
}

.ptz-panel {
  width: 406px;
  min-width: 340px;
  background-color: #ffffff;
  border-left: 1px solid #e4e7ed;
  display: flex;
  flex-direction: column;
  overflow: hidden;
}

.ptz-panel-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 12px 16px;
  border-bottom: 1px solid #e4e7ed;
  font-size: 15px;
  font-weight: bold;
}

.ptz-panel-header .el-icon-close {
  cursor: pointer;
  font-size: 18px;
  color: #80868B;
}

.ptz-panel-header .el-icon-close:hover {
  color: #1A73E8;
}

.ptz-panel-body {
  flex: 1;
  display: flex;
  flex-direction: column;
  overflow: hidden;
  padding: 12px 16px;
}

.ptz-preset-section {
  flex: 1;
  overflow-y: auto;
  margin-bottom: 8px;
}

.ptz-control-section {
  flex-shrink: 0;
}

.section-title {
  font-size: 14px;
  font-weight: 600;
  color: #303133;
  margin-bottom: 10px;
  padding-bottom: 6px;
  border-bottom: 1px solid #ebeef5;
}

.ptz-divider {
  height: 1px;
  background-color: #e4e7ed;
  margin: 12px 0;
}

.ptz-empty-tip {
  display: flex;
  align-items: center;
  justify-content: center;
  height: 100%;
  color: #80868B;
  font-size: 14px;
}

.global-player-control {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 14px;
}

/* 全部关闭：柔和文字按钮 */
.close-all-btn {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  margin-right: 12px;
  padding: 4px 12px;
  font-size: 13px;
  color: #5F6368;
  background: #f1f3f4;
  border: 1px solid #e8eaed;
  border-radius: 999px;
  cursor: pointer;
  user-select: none;
  transition: color 0.15s ease, background 0.15s ease;
}

.close-all-btn:hover {
  color: #ea4335;
  background: #fdeceb;
  border-color: #f9d3d0;
}

/* 单窗格关闭：右上角悬停浮现的柔和玻璃按钮 */
.tile-close {
  position: absolute;
  top: 8px;
  right: 8px;
  z-index: 20;
  width: 26px;
  height: 26px;
  display: flex;
  align-items: center;
  justify-content: center;
  border-radius: 50%;
  color: rgba(255, 255, 255, 0.85);
  background: rgba(15, 22, 30, 0.45);
  border: 1px solid rgba(255, 255, 255, 0.14);
  cursor: pointer;
  opacity: 0;
  transition: opacity 0.18s ease, background 0.18s ease;
  backdrop-filter: blur(4px);
  -webkit-backdrop-filter: blur(4px);
}

.tile-close i {
  font-size: 14px;
  line-height: 1;
}

.play-box:hover .tile-close {
  opacity: 1;
}

.tile-close:hover {
  background: rgba(234, 67, 53, 0.75);
  border-color: rgba(255, 255, 255, 0.3);
}

.player-container {
  flex: 1;
  display: flex;
  justify-content: center;
  align-items: center;
  padding: 14px 16px 16px;
  overflow: hidden;
  background: #F8F9FA;
}

.play-grid {
  width: 100%;
  height: 100%;
  max-height: calc(100vh - 180px);
  aspect-ratio: 16/9;
  border: none;
  border-radius: 0;
  overflow: visible;
  box-shadow: none;
}

.btn {
  margin: 0 10px;
  cursor: pointer;
  color: #5F6368;
  transition: color 0.15s ease;
}

.btn:hover {
  color: #1A73E8;
}

.btn.active {
  color: #1A73E8;
}

.sidebar-toggle {
  margin: 0 2px;
  font-size: 18px;
  vertical-align: middle;
}

.divider {
  display: inline-block;
  width: 1px;
  height: 16px;
  background-color: #d8e2ee;
  margin: 0 8px;
  vertical-align: middle;
}

.play-box {
  /* 独立圆角卡片 + 中性灰蓝，减少「黑窗贴浅蓝缝」的割裂感 */
  background: linear-gradient(165deg, #5F6368 0%, #3a4556 46%, #323c4b 100%);
  display: flex;
  align-items: center;
  justify-content: center;
  overflow: hidden;
  position: relative;
  border-radius: 12px;
  border: 1px solid rgba(255, 255, 255, 0.08);
  box-shadow: 0 1px 2px rgba(60, 64, 67, 0.04), 0 8px 20px rgba(60, 64, 67, 0.06);
  cursor: pointer;
  transition: border-color 0.15s ease, box-shadow 0.15s ease;
}

.play-box::before {
  content: '';
  position: absolute;
  inset: 0;
  background:
    radial-gradient(80% 60% at 50% 38%, rgba(255, 255, 255, 0.06) 0%, rgba(255, 255, 255, 0) 70%);
  pointer-events: none;
  z-index: 0;
}

/* 内侧选中环：不受 overflow:hidden 裁切，空窗/有画面都可见 */
.play-box.redborder {
  border-color: rgba(26, 115, 232, 0.55);
  z-index: 2;
  box-shadow:
    0 1px 2px rgba(60, 64, 67, 0.04),
    0 8px 20px rgba(26, 115, 232, 0.14);
}

.play-box.redborder::after {
  content: '';
  position: absolute;
  inset: 3px;
  border-radius: 9px;
  border: 2.5px solid #1A73E8;
  box-shadow:
    0 0 0 1.5px rgba(255, 255, 255, 0.92),
    inset 0 0 0 1px rgba(255, 255, 255, 0.35);
  pointer-events: none;
  z-index: 12;
}

.no-signal {
  position: relative;
  z-index: 1;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 6px;
  color: #b7c2d0;
  user-select: none;
  padding: 16px;
  text-align: center;
}

.no-signal-icon {
  width: 44px;
  height: 44px;
  border-radius: 12px;
  display: grid;
  place-items: center;
  color: rgba(226, 232, 240, 0.72);
  background: rgba(255, 255, 255, 0.06);
  border: 1px solid rgba(255, 255, 255, 0.08);
  margin-bottom: 4px;
}

.no-signal-title {
  color: rgba(241, 245, 249, 0.88);
  font-size: 13px;
  font-weight: 560;
  letter-spacing: 0.06em;
}

.pull-countdown {
  position: absolute;
  inset: 0;
  z-index: 5;
  display: flex;
  align-items: center;
  justify-content: center;
  pointer-events: none;
  /* 与窗格灰蓝底同色系，略提亮半透，避免「黑罩」突兀 */
  background:
    linear-gradient(165deg, rgba(74, 85, 104, 0.72) 0%, rgba(58, 69, 86, 0.78) 50%, rgba(50, 60, 75, 0.82) 100%);
  backdrop-filter: blur(4px);
  -webkit-backdrop-filter: blur(4px);
  border-radius: inherit;
  opacity: 1;
  transition: opacity 0.3s ease;
}

.pull-countdown.is-fading {
  opacity: 0;
}

.pull-countdown.is-fading .pull-countdown-num {
  animation: none;
  opacity: 0;
  transition: opacity 0.2s ease;
}

.pull-countdown-num {
  font-size: clamp(56px, 12vw, 92px);
  font-weight: 620;
  letter-spacing: -0.04em;
  color: #ffffff;
  text-shadow: 0 8px 28px rgba(60, 64, 67, 0.28);
  font-variant-numeric: tabular-nums;
  font-family: -apple-system, BlinkMacSystemFont, "SF Pro Display", "Segoe UI", Roboto, "Helvetica Neue", Arial, sans-serif;
  animation: pull-count-pop 0.72s cubic-bezier(0.22, 1, 0.36, 1);
  will-change: transform, opacity;
}

@keyframes pull-count-pop {
  0% {
    opacity: 0;
    transform: scale(1.28);
    filter: blur(2px);
  }
  28% {
    opacity: 1;
    filter: blur(0);
  }
  100% {
    opacity: 0.92;
    transform: scale(1);
  }
}

@media (prefers-reduced-motion: reduce) {
  .pull-countdown-num {
    animation: none;
  }
}

.play-box-2-1 {
  grid-column: 1 / span 2;
  grid-row: 1 / span 2;
}

/* Responsive adjustments for smaller screens */
@media (max-width: 576px) {
  .control-bar {
    flex-direction: column;
    height: auto;
    padding: 5px 0;
  }

  .split-controls, .fullscreen-control {
    width: 100%;
    text-align: center;
    padding: 5px 0;
  }

  .btn {
    margin: 0 5px;
  }
}


</style>
