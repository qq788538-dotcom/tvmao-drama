// 文本节点的 AI 生成输入条：选文本/视觉模型 + 输入指令，
// 连了上游图片节点时自动作为视觉输入（图片反推提示词场景）。提交走 /canvas-tasks
// 统一 DB 队列，结果由后端 sink 权威写回 settings.text，轮询在 TextNode 里。
import { useState } from 'react';
import { ArrowUp, Check, ChevronDown, ImageIcon } from 'lucide-react';
import { useQuery } from '@tanstack/react-query';
import { useCanvasStore, useConnectedInputs } from '../../store';
import { persistNodeById, flushNodePatch, scheduleNodePatch } from '../../persistence/canvasMutations';
import { listRuntimeModels, submitCanvasTask } from '@/shared/api';
import { CLOUD_SIGN_IN_LABEL, useUpstreamGate } from '@/modules/settings/upstreamStatus';

export function TextGenPanel({ nodeId }: { nodeId: string }) {
  const node = useCanvasStore((s) => s.nodes.find((n) => n.id === nodeId));
  const updateNode = useCanvasStore((s) => s.updateNode);
  const updateNodeSettings = useCanvasStore((s) => s.updateNodeSettings);
  const linked = useConnectedInputs(nodeId);
  const [modelOpen, setModelOpen] = useState(false);

  const modelsQuery = useQuery({
    queryKey: ['runtime-models'],
    queryFn: listRuntimeModels,
    networkMode: 'always', // 发往本机 sidecar：系统报告离线时不暂停
    staleTime: 60_000,
  });
  // 云端模式：未登录时模型处显示「登录后使用」，生成按钮本版本不可用（云端生成即将支持）。自填模式下全是 false。
  const gate = useUpstreamGate();

  if (!node) return null;

  // 模型下拉的口径：/models 里 type==='text' 的行。
  // VL（视觉）模型也配成 text 类型——是否吃图由模型的 requestTemplate 决定。
  const textModels = (modelsQuery.data ?? []).filter((m) => m.type === 'text');
  // 节点里存的模型已不在列表（内置模型改名/下线，如 gpt-5.5 → gpt-latest）时回退到第一个，
  // 否则会拿一个不存在的 id 提交。模型列表未加载完时保持原值，避免闪一下被改写。
  const savedModelId = node.settings?.modelId as string | undefined;
  const savedValid = savedModelId && (!modelsQuery.data || textModels.some((m) => m.modelId === savedModelId));
  const selectedModelId = (savedValid ? savedModelId : undefined) ?? textModels[0]?.modelId ?? '';
  const selectedModel = textModels.find((m) => m.modelId === selectedModelId);

  // 指令存 settings.genPrompt——不能占 settings.text（那是正文），也别叫 prompt
  //（gen-image 的字段名，语义是「生成媒体的提示词」，混用会让 CLI/agent 误读）。
  const genPrompt = (node.settings?.genPrompt as string | undefined) ?? '';
  const isGenerating = node.status === 'generating';
  const linkedImageCount = linked.images.length;
  const canSubmit = !isGenerating && !gate.submitBlocked && Boolean(selectedModelId) && genPrompt.trim().length > 0;

  const handleGenerate = async () => {
    if (!canSubmit) return;
    // 提交时现取一次：与渲染期订阅值等价，但不依赖这次渲染是否已追上 store。
    const linked = useCanvasStore.getState().getConnectedInputs(nodeId);
    const inputs: Record<string, unknown> = { prompt: genPrompt.trim() };
    if (linked.images.length > 0) {
      // 与 gen-image 的入参命名对齐：images 全量 + image 首张，模板端两种写法都好接。
      inputs.images = linked.images;
      inputs.image = linked.images[0];
    }
    updateNode(nodeId, { status: 'generating', error: undefined, taskId: undefined });
    // 先把「生成中」状态落库再发任务（同 GenImageNode：刷新页面能恢复轮询）。
    persistNodeById(nodeId);
    try {
      const projectId =
        Number(window.location.pathname.split('/canvas/')[1]?.split('/')[0]) || undefined;
      const task = await submitCanvasTask({
        projectId: projectId!,
        nodeId,
        modelId: selectedModelId,
        inputs,
      });
      updateNode(nodeId, { taskId: task.taskId });
      persistNodeById(nodeId);
    } catch (err: unknown) {
      const e = err as { response?: { data?: { error?: string } }; message?: string };
      updateNode(nodeId, {
        status: 'failed',
        error: e?.response?.data?.error || e?.message || '生成失败',
        taskId: undefined,
      });
      persistNodeById(nodeId);
    }
  };

  return (
    <div
      className="bg-card rounded-2xl border border-border shadow-xl p-3 flex flex-col gap-2"
      onMouseDown={(e) => e.stopPropagation()}
      onWheel={(e) => e.stopPropagation()}
    >
      <textarea
        value={genPrompt}
        onChange={(e) => {
          updateNodeSettings(nodeId, { genPrompt: e.target.value });
          scheduleNodePatch(nodeId, { settings: { genPrompt: e.target.value } });
        }}
        onBlur={() => {
          void flushNodePatch(nodeId);
        }}
        placeholder={
          linkedImageCount > 0
            ? '写下指令，例如：根据图片，帮我生成提示词'
            : '写下你想生成的内容，例如：写一段城市夜景的分镜描述'
        }
        rows={2}
        disabled={isGenerating}
        className="w-full resize-none outline-none text-sm bg-transparent text-foreground placeholder-muted-foreground custom-scrollbar border-none p-1"
      />
      <div className="flex items-center justify-between">
        <div className="relative">
          <button
            type="button"
            onClick={(e) => {
              e.stopPropagation();
              if (gate.signInRequired) gate.openAccount();
              else setModelOpen((v) => !v);
            }}
            className="flex items-center gap-1.5 px-2 py-1 rounded-lg text-xs text-foreground bg-transparent border-none cursor-pointer hover:bg-accent/60 transition-colors"
          >
            {gate.signInRequired ? CLOUD_SIGN_IN_LABEL : (selectedModel?.name ?? (modelsQuery.isLoading ? '加载模型…' : '无可用模型'))}
            <ChevronDown size={12} className="text-muted-foreground" />
          </button>
          {modelOpen && (
            <div className="absolute bottom-full left-0 mb-1 min-w-[180px] max-h-56 overflow-y-auto custom-scrollbar bg-popover border border-border rounded-xl shadow-xl py-1 z-40">
              {gate.stale && gate.notice && textModels.length > 0 && (
                <div className="px-3 py-1.5 text-[11px] text-amber-500">{gate.notice}</div>
              )}
              {textModels.map((m) => (
                <button
                  key={m.modelId}
                  type="button"
                  onClick={(e) => {
                    e.stopPropagation();
                    updateNodeSettings(nodeId, { modelId: m.modelId });
                    scheduleNodePatch(nodeId, { settings: { modelId: m.modelId } });
                    void flushNodePatch(nodeId);
                    setModelOpen(false);
                  }}
                  className="w-full flex items-center justify-between gap-2 px-3 py-1.5 text-xs text-left text-foreground bg-transparent border-none cursor-pointer hover:bg-accent/60"
                >
                  <span className="truncate">{m.name}</span>
                  {m.modelId === selectedModelId && <Check size={12} className="text-green-500 shrink-0" />}
                </button>
              ))}
              {textModels.length === 0 && (
                <div className="px-3 py-1.5 text-xs text-muted-foreground">{gate.notice || '请在设置中配置文本模型'}</div>
              )}
            </div>
          )}
        </div>
        <div className="flex items-center gap-2">
          {linkedImageCount > 0 && (
            <span className="flex items-center gap-1 text-[11px] text-muted-foreground" title="已连接的上游图片将作为视觉输入">
              <ImageIcon size={12} />
              {linkedImageCount}
            </span>
          )}
          <button
            type="button"
            onClick={handleGenerate}
            disabled={!canSubmit}
            title={isGenerating ? '生成中…' : gate.submitBlocked ? gate.submitHint : '生成'}
            className={`w-8 h-8 rounded-full flex items-center justify-center border-none transition-colors ${
              canSubmit
                ? 'bg-foreground text-background cursor-pointer hover:opacity-85'
                : 'bg-muted text-muted-foreground cursor-not-allowed'
            }`}
          >
            <ArrowUp size={15} />
          </button>
        </div>
      </div>
    </div>
  );
}
